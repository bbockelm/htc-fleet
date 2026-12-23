package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"authelia.com/provider/oauth2"
	hoauth2 "authelia.com/provider/oauth2/handler/oauth2"
	"authelia.com/provider/oauth2/handler/pkce"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/secret"
)

// Apps that read as a person over MCP are clients whose identifier is the URL
// of their metadata (a Client ID Metadata Document). They have no row in
// clients, and their codes and tokens are kept in app_tokens, apart from those
// of hosts: an authorization code, its PKCE request, access tokens and refresh
// tokens. A code and its PKCE request have the same signature.
//
// Each person's approval of an app is a row of app_grants, which every code
// and token of the approval names by its request_id. It records who approved
// it and the groups that mattered as of groups_at, the person's sign-in then
// or since, and ends on its own: idle for too long, at expires_at, or when it
// is revoked. The browser session that approved it has no part in it.
//
// A refresh token that is used again after it was rotated ends its grant,
// unless it was rotated less than RefreshReuseGrace ago: an app that sent
// the same refresh token more than once at the same moment is refused, and
// keeps the tokens of the request that succeeded.

const appSchema = `
CREATE TABLE IF NOT EXISTS app_tokens (
	signature  TEXT NOT NULL,
	kind       TEXT NOT NULL,
	request_id TEXT NOT NULL,
	client_id  TEXT NOT NULL,
	active     INTEGER NOT NULL DEFAULT 1,
	rotated_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL,
	request    TEXT NOT NULL,
	PRIMARY KEY (signature, kind)
);
CREATE INDEX IF NOT EXISTS app_tokens_request ON app_tokens(request_id, kind);
CREATE INDEX IF NOT EXISTS app_tokens_expires ON app_tokens(expires_at);
CREATE TABLE IF NOT EXISTS app_grants (
	id         TEXT PRIMARY KEY,
	request_id TEXT NOT NULL UNIQUE,
	principal  TEXT NOT NULL,
	name       TEXT NOT NULL,
	client_id  TEXT NOT NULL,
	app_name   TEXT NOT NULL,
	groups     TEXT NOT NULL,
	groups_at  INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS app_grants_principal ON app_grants(principal);
`

// Kinds of rows in app_tokens.
const (
	appCode    = "code"
	appPKCE    = "pkce"
	appAccess  = "access"
	appRefresh = "refresh"
)

// RefreshReuseGrace is how long after its rotation a refresh token used again
// is refused without ending its grant.
const RefreshReuseGrace = 30 * time.Second

// IsApp reports whether a client is an app, named by the URL of its metadata.
func IsApp(clientID string) bool { return oauth2.IsClientIdentifierURL(clientID) }

var (
	_ hoauth2.AuthorizeCodeStorage = (*OAuth)(nil)
	_ hoauth2.RefreshTokenStorage  = (*OAuth)(nil)
	_ pkce.Storage                 = (*OAuth)(nil)
)

// storedApp is an app's client as a stored request names it. The library
// reads the client of a request it is handling from the app's metadata; this
// one only says which it was.
type storedApp struct{ *oauth2.DefaultClient }

func (storedApp) IsClientIDMetadataDocumentClient() bool { return true }

func appClient(id string) oauth2.Client {
	return storedApp{&oauth2.DefaultClient{ID: id, Public: true, Scopes: []string{api.ScopePerson},
		GrantTypes: []string{api.GrantAuthorizationCode, api.GrantRefreshToken}, ResponseTypes: []string{"code"}}}
}

// expiry is when a request's token of type t expires, or after life if the
// request does not say.
func (s *Store) expiry(r oauth2.Requester, t oauth2.TokenType, life time.Duration) int64 {
	if at := r.GetSession().GetExpiresAt(t); !at.IsZero() {
		return millis(at)
	}
	return millis(s.now().Add(life))
}

func (o *OAuth) createApp(ctx context.Context, kind, signature string, r oauth2.Requester, expires int64) error {
	g, err := grantOf(r)
	if err != nil {
		return err
	}
	_, err = o.s.conn(ctx).ExecContext(ctx, `INSERT INTO app_tokens (signature, kind, request_id, client_id, expires_at, request) VALUES (?,?,?,?,?,?)`,
		signature, kind, r.GetID(), r.GetClient().GetID(), expires, g)
	return err
}

// getApp finds a row. inactive is returned with the request if the row is no
// longer active; ErrNotFound alone if it is a refresh token rotated within
// RefreshReuseGrace.
func (o *OAuth) getApp(ctx context.Context, kind, signature string, session oauth2.Session, inactive error) (oauth2.Requester, error) {
	var client, stored string
	var active bool
	var rotated int64
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT client_id, active, rotated_at, request FROM app_tokens WHERE signature = ? AND kind = ?`, signature, kind).
		Scan(&client, &active, &rotated, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, oauth2.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !active && o.justRotated(kind, rotated) {
		return nil, oauth2.ErrNotFound
	}
	r, err := o.request(ctx, client, stored, session)
	if err == nil && !active {
		err = inactive
	}
	return r, err
}

// justRotated reports whether a refresh token was rotated at rotated, in
// milliseconds, less than RefreshReuseGrace ago.
func (o *OAuth) justRotated(kind string, rotated int64) bool {
	return kind == appRefresh && rotated != 0 && millis(o.s.now()) < rotated+RefreshReuseGrace.Milliseconds()
}

func (o *OAuth) deleteApp(ctx context.Context, kind, signature string) error {
	_, err := o.s.conn(ctx).ExecContext(ctx, `DELETE FROM app_tokens WHERE signature = ? AND kind = ?`, signature, kind)
	return err
}

// CreateAuthorizeCodeSession stores an app's authorization code.
func (o *OAuth) CreateAuthorizeCodeSession(ctx context.Context, signature string, r oauth2.Requester) error {
	if !IsApp(r.GetClient().GetID()) {
		return errNotOffered
	}
	return o.createApp(ctx, appCode, signature, r, o.s.expiry(r, oauth2.AuthorizeCode, 10*time.Minute))
}

// GetAuthorizeCodeSession finds an authorization code.
func (o *OAuth) GetAuthorizeCodeSession(ctx context.Context, signature string, session oauth2.Session) (oauth2.Requester, error) {
	return o.getApp(ctx, appCode, signature, session, oauth2.ErrInvalidatedAuthorizeCode)
}

// InvalidateAuthorizeCodeSession marks a code as redeemed.
func (o *OAuth) InvalidateAuthorizeCodeSession(ctx context.Context, signature string) error {
	return execOne(ctx, o.s.conn(ctx), oauth2.ErrNotFound, `UPDATE app_tokens SET active = 0 WHERE signature = ? AND kind = ?`, signature, appCode)
}

// CreatePKCERequestSession stores the PKCE challenge of a code.
func (o *OAuth) CreatePKCERequestSession(ctx context.Context, signature string, r oauth2.Requester) error {
	return o.createApp(ctx, appPKCE, signature, r, o.s.expiry(r, oauth2.AuthorizeCode, 10*time.Minute))
}

// GetPKCERequestSession finds the PKCE challenge of a code.
func (o *OAuth) GetPKCERequestSession(ctx context.Context, signature string, session oauth2.Session) (oauth2.Requester, error) {
	return o.getApp(ctx, appPKCE, signature, session, oauth2.ErrNotFound)
}

// DeletePKCERequestSession forgets the PKCE challenge of a code.
func (o *OAuth) DeletePKCERequestSession(ctx context.Context, signature string) error {
	return o.deleteApp(ctx, appPKCE, signature)
}

// SetPKCEChallengeUsed records that a client used a challenge.
func (o *OAuth) SetPKCEChallengeUsed(ctx context.Context, clientID, challenge string, expires time.Time) error {
	return o.s.used(ctx, secret.Hash("pkce\n"+clientID+"\n"+challenge), expires, oauth2.ErrPKCEChallengeReused)
}

// CreateRefreshTokenSession stores an app's refresh token.
func (o *OAuth) CreateRefreshTokenSession(ctx context.Context, signature, _ string, r oauth2.Requester) error {
	if !IsApp(r.GetClient().GetID()) {
		return errNotOffered
	}
	return o.createApp(ctx, appRefresh, signature, r, o.s.expiry(r, oauth2.RefreshToken, 30*24*time.Hour))
}

// GetRefreshTokenSession finds a refresh token. One that was rotated is
// returned with ErrInactiveToken, which ends its grant, or is not found if it
// was rotated within RefreshReuseGrace.
func (o *OAuth) GetRefreshTokenSession(ctx context.Context, signature string, session oauth2.Session) (oauth2.Requester, error) {
	return o.getApp(ctx, appRefresh, signature, session, oauth2.ErrInactiveToken)
}

// DeleteRefreshTokenSession forgets a refresh token.
func (o *OAuth) DeleteRefreshTokenSession(ctx context.Context, signature string) error {
	return o.deleteApp(ctx, appRefresh, signature)
}

// UpdateRefreshTokenSession replaces what is stored of a refresh token.
func (o *OAuth) UpdateRefreshTokenSession(ctx context.Context, signature string, r oauth2.Requester) error {
	g, err := grantOf(r)
	if err != nil {
		return err
	}
	return execOne(ctx, o.s.conn(ctx), oauth2.ErrNotFound, `UPDATE app_tokens SET request = ? WHERE signature = ? AND kind = ?`, g, signature, appRefresh)
}

// RotateRefreshToken deactivates a refresh token and ends the access tokens
// of its grant.
func (o *OAuth) RotateRefreshToken(ctx context.Context, requestID, signature string) error {
	c := o.s.conn(ctx)
	res, err := c.ExecContext(ctx, `UPDATE app_tokens SET active = 0, rotated_at = ? WHERE signature = ? AND kind = ? AND active = 1`,
		millis(o.s.now()), signature, appRefresh)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var rotated int64
		err := c.QueryRowContext(ctx, `SELECT rotated_at FROM app_tokens WHERE signature = ? AND kind = ?`, signature, appRefresh).Scan(&rotated)
		if errors.Is(err, sql.ErrNoRows) || err == nil && o.justRotated(appRefresh, rotated) {
			return oauth2.ErrNotFound
		}
		if err != nil {
			return err
		}
		return oauth2.ErrInactiveToken
	}
	return o.RevokeAccessToken(ctx, requestID)
}

// RevokeRefreshToken ends a grant: its refresh tokens and the grant itself. It
// is called when a rotated refresh token or a used code comes back, and when
// the app gives up its access. Rotated refresh tokens stay, inactive, so that
// their reuse is still recognized; the access tokens are revoked apart.
func (o *OAuth) RevokeRefreshToken(ctx context.Context, requestID string) error {
	return o.s.InTx(ctx, func(ctx context.Context) error {
		c := o.s.conn(ctx)
		if _, err := c.ExecContext(ctx, `DELETE FROM app_tokens WHERE request_id = ? AND kind = ? AND active = 1`, requestID, appRefresh); err != nil {
			return err
		}
		g, err := scanAppGrant(c.QueryRowContext(ctx, `SELECT `+appGrantColumns+` FROM app_grants WHERE request_id = ?`, requestID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := execOne(ctx, c, ErrNotFound, `DELETE FROM app_grants WHERE id = ?`, g.ID); err != nil {
			return err
		}
		return o.s.auditAppGrantEnded(ctx, c, g, "a token or code of it was used again, or the app gave up its access")
	})
}

// RevokeApp ends every grant and token of an app.
func (o *OAuth) RevokeApp(ctx context.Context, clientID string) error {
	return o.s.InTx(ctx, func(ctx context.Context) error {
		c := o.s.conn(ctx)
		grants, err := appGrantsWhere(ctx, c, `client_id = ?`, clientID)
		if err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM app_tokens WHERE client_id = ? AND kind IN (?, ?)`, clientID, appAccess, appRefresh); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM app_grants WHERE client_id = ?`, clientID); err != nil {
			return err
		}
		for _, g := range grants {
			if err := o.s.auditAppGrantEnded(ctx, c, g, "the app's metadata now names another app"); err != nil {
				return err
			}
		}
		return nil
	})
}

// appGrantsWhere returns the grants that where admits.
func appGrantsWhere(ctx context.Context, q querier, where string, args ...any) ([]*AppGrant, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+appGrantColumns+` FROM app_grants WHERE `+where, args...) //nolint:gosec // fixed conditions
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*AppGrant
	for rows.Next() {
		g, err := scanAppGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// auditAppGrantEnded notes that a grant ended without anybody asking.
func (s *Store) auditAppGrantEnded(ctx context.Context, c conn, g *AppGrant, why string) error {
	t, ok := c.(*sql.Tx)
	if !ok {
		return errors.New("a grant's end is audited inside a transaction")
	}
	return s.audit(ctx, t, Service, AppRevoked, "", fmt.Sprintf("%s (%s) may no longer read machines as %s (%s): %s.", quote(g.AppName), g.ClientID,
		quote(g.Name), g.Principal, why), Fields{"Client": g.ClientID, "Person": g.Principal, "Name": g.Name, "Reason": why})
}

// AppGrant is a person's approval of an app.
type AppGrant struct {
	ID        string // what people name it by
	RequestID string // of its codes and tokens
	Principal string // who approved it
	Name      string
	ClientID  string
	AppName   string
	// Groups are those that mattered when the person signed in at GroupsAt,
	// for the approval or since.
	Groups    []string
	GroupsAt  time.Time
	CreatedAt time.Time
	UsedAt    time.Time // to the minute
	ExpiresAt time.Time // at the latest
}

// Ends is when g ends if it is not used again, with idle.
func (g *AppGrant) Ends(idle time.Duration) time.Time {
	return minTime(g.ExpiresAt, g.UsedAt.Add(idle))
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

const appGrantColumns = `id, request_id, principal, name, client_id, app_name, groups, groups_at, created_at, used_at, expires_at`

func scanAppGrant(row interface{ Scan(...any) error }) (*AppGrant, error) {
	var g AppGrant
	var groups string
	var groupsAt, created, used, expires int64
	if err := row.Scan(&g.ID, &g.RequestID, &g.Principal, &g.Name, &g.ClientID, &g.AppName, &groups, &groupsAt, &created, &used,
		&expires); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(groups), &g.Groups); err != nil {
		return nil, err
	}
	g.GroupsAt, g.CreatedAt, g.UsedAt, g.ExpiresAt = fromMillis(groupsAt), fromMillis(created), fromMillis(used), fromMillis(expires)
	return &g, nil
}

// AddAppGrant records a person's approval of an app, which lasts at most
// lifetime. It sets the grant's ID and times.
func (s *Store) AddAppGrant(ctx context.Context, g *AppGrant, lifetime time.Duration) error {
	now := s.now()
	g.ID, g.CreatedAt, g.UsedAt, g.ExpiresAt = secret.New(), now, now, now.Add(lifetime)
	if g.Groups == nil {
		g.Groups = []string{}
	}
	if err := s.latestGroups(ctx, g); err != nil {
		return err
	}
	_, err := s.conn(ctx).ExecContext(ctx, `INSERT INTO app_grants (`+appGrantColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		g.ID, g.RequestID, g.Principal, g.Name, g.ClientID, g.AppName, toJSON(g.Groups), millis(g.GroupsAt), millis(now), millis(now),
		millis(g.ExpiresAt))
	return err
}

// UseAppGrant returns the live grant of the codes and tokens of requestID, and
// notes its use. One idle for longer than idle, or past its end, is ended,
// with its tokens, and ErrNotFound is returned.
func (s *Store) UseAppGrant(ctx context.Context, requestID string, idle time.Duration) (*AppGrant, error) {
	g, err := scanAppGrant(s.conn(ctx).QueryRowContext(ctx, `SELECT `+appGrantColumns+` FROM app_grants WHERE request_id = ?`, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	if !now.Before(g.Ends(idle)) {
		return nil, errors.Join(ErrNotFound, s.InTx(ctx, func(ctx context.Context) error {
			if err := s.endAppGrant(ctx, g); err != nil {
				return err
			}
			return s.auditAppGrantEnded(ctx, s.conn(ctx), g, appGrantLapsed(g, now))
		}))
	}
	if now.Sub(g.UsedAt) >= time.Minute {
		// It may have been revoked since it was read.
		if err := execOne(ctx, s.conn(ctx), ErrNotFound, `UPDATE app_grants SET used_at = ? WHERE id = ?`, millis(now), g.ID); err != nil {
			return nil, err
		}
		g.UsedAt = fromMillis(millis(now))
	}
	return g, nil
}

// endAppGrant deletes a grant and its codes and tokens.
func (s *Store) endAppGrant(ctx context.Context, g *AppGrant) error {
	c := s.conn(ctx)
	if _, err := c.ExecContext(ctx, `DELETE FROM app_tokens WHERE request_id = ?`, g.RequestID); err != nil {
		return err
	}
	return execOne(ctx, c, ErrNotFound, `DELETE FROM app_grants WHERE id = ?`, g.ID)
}

// AppGrants returns the live grants of a person, or everybody's if principal
// is empty, the newest first.
func (s *Store) AppGrants(ctx context.Context, principal string, idle time.Duration) ([]*AppGrant, error) {
	now := millis(s.now())
	rows, err := s.read.QueryContext(ctx, `SELECT `+appGrantColumns+` FROM app_grants
		WHERE (?1 = '' OR principal = ?1) AND expires_at > ?2 AND used_at > ?3 ORDER BY created_at DESC, id`,
		principal, now, now-idle.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*AppGrant{}
	for rows.Next() {
		g, err := scanAppGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RevokeAppGrant ends the grant with id at once, with its tokens, as a asked.
// If owner is not empty, the grant must be theirs. It returns the grant, or
// ErrNotFound.
func (s *Store) RevokeAppGrant(ctx context.Context, a Actor, id, owner string) (*AppGrant, error) {
	var g *AppGrant
	err := s.InTx(ctx, func(ctx context.Context) error {
		var err error
		g, err = scanAppGrant(s.conn(ctx).QueryRowContext(ctx, `SELECT `+appGrantColumns+` FROM app_grants WHERE id = ? AND (?2 = '' OR principal = ?2)`,
			id, owner))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.endAppGrant(ctx, g); err != nil {
			return err
		}
		return s.Audit(ctx, a, AppRevoked, "", fmt.Sprintf("%s (%s) may no longer read machines as %s (%s).", quote(g.AppName), g.ClientID,
			quote(g.Name), g.Principal), Fields{"Client": g.ClientID, "Person": g.Principal, "Name": g.Name})
	})
	return g, err
}

// signedInApps gives a person's grants the groups of a new sign-in.
func signedInApps(ctx context.Context, t *sql.Tx, a Actor, groups []string, at time.Time) error {
	if groups == nil {
		groups = []string{}
	}
	_, err := t.ExecContext(ctx, `UPDATE app_grants SET name = ?, groups = ?, groups_at = ? WHERE principal = ?`,
		a.Name, toJSON(groups), millis(at), a.Principal)
	return err
}

// appGrantLapsed says why a grant past its end ended.
func appGrantLapsed(g *AppGrant, now time.Time) string {
	if !now.Before(g.ExpiresAt) {
		return "it reached the end of its lifetime"
	}
	return "it was not used for too long"
}

// pruneAppGrants ends the grants past their end, or unused for idle if it is
// not zero.
func (s *Store) pruneAppGrants(ctx context.Context, t *sql.Tx, now time.Time, idle time.Duration) error {
	where, args := `expires_at < ?`, []any{millis(now)}
	if idle > 0 {
		where, args = where+` OR used_at < ?`, append(args, millis(now.Add(-idle)))
	}
	grants, err := appGrantsWhere(ctx, t, where, args...)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if _, err := t.ExecContext(ctx, `DELETE FROM app_grants WHERE id = ?`, g.ID); err != nil {
			return err
		}
		if err := s.auditAppGrantEnded(ctx, t, g, appGrantLapsed(g, now)); err != nil {
			return err
		}
	}
	return nil
}

// latestGroups gives g the groups of its person's last sign-in, if that came
// after the sign-in that g's groups are from: the person's other grants carry
// them, and with none, g gets no groups.
func (s *Store) latestGroups(ctx context.Context, g *AppGrant) error {
	c := s.conn(ctx)
	var last int64
	err := c.QueryRowContext(ctx, `SELECT last_at FROM people WHERE principal = ?`, g.Principal).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) || err == nil && last <= millis(g.GroupsAt) {
		return nil
	}
	if err != nil {
		return err
	}
	var groups string
	var at int64
	err = c.QueryRowContext(ctx, `SELECT groups, groups_at FROM app_grants WHERE principal = ? AND groups_at >= ? ORDER BY groups_at DESC LIMIT 1`,
		g.Principal, last).Scan(&groups, &at)
	if errors.Is(err, sql.ErrNoRows) {
		g.Groups, g.GroupsAt = []string{}, fromMillis(last)
		return nil
	}
	if err != nil {
		return err
	}
	g.Groups = []string{}
	if err := json.Unmarshal([]byte(groups), &g.Groups); err != nil {
		return err
	}
	g.GroupsAt = fromMillis(at)
	return nil
}
