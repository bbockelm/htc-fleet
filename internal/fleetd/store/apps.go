package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"authelia.com/provider/oauth2"
	hoauth2 "authelia.com/provider/oauth2/handler/oauth2"
	"authelia.com/provider/oauth2/handler/pkce"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// Apps that read as a person over MCP are clients whose identifier is the URL
// of their metadata (a Client ID Metadata Document). They have no row in
// clients, and their codes and tokens are kept in app_tokens, apart from those
// of hosts: an authorization code, its PKCE request, access tokens and refresh
// tokens. A code and its PKCE request have the same signature.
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

// RevokeRefreshToken ends the refresh tokens of a grant. Rotated ones stay,
// inactive, so that their reuse is still recognized.
func (o *OAuth) RevokeRefreshToken(ctx context.Context, requestID string) error {
	_, err := o.s.conn(ctx).ExecContext(ctx, `DELETE FROM app_tokens WHERE request_id = ? AND kind = ? AND active = 1`, requestID, appRefresh)
	return err
}

// RevokeApp ends every token of an app.
func (o *OAuth) RevokeApp(ctx context.Context, clientID string) error {
	_, err := o.s.conn(ctx).ExecContext(ctx, `DELETE FROM app_tokens WHERE client_id = ? AND kind IN (?, ?)`, clientID, appAccess, appRefresh)
	return err
}
