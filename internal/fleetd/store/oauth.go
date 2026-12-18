package store

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"time"

	"authelia.com/provider/jose"
	"authelia.com/provider/oauth2"
	hoauth2 "authelia.com/provider/oauth2/handler/oauth2"
	"authelia.com/provider/oauth2/handler/rfc8628"
	"authelia.com/provider/oauth2/storage"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// OAuth is the part of the store that the OAuth library uses. Codes and
// tokens are stored only as the signatures that the library makes of them.
type OAuth struct{ s *Store }

// OAuth returns the store for the OAuth library.
func (s *Store) OAuth() *OAuth { return &OAuth{s} }

var (
	_ oauth2.Storage                 = (*OAuth)(nil)
	_ hoauth2.CoreStorage            = (*OAuth)(nil)
	_ hoauth2.TokenRevocationStorage = (*OAuth)(nil)
	_ rfc8628.Storage                = (*OAuth)(nil)
	_ rfc8628.DecisionStorage        = (*OAuth)(nil)
	_ rfc8628.PollStorage            = (*OAuth)(nil)
	_ rfc8628.ClaimStorage           = (*OAuth)(nil)
	_ storage.Transactional          = (*OAuth)(nil)
)

// PublicJWK is a host's key as the service registers it.
func PublicJWK(pub *mldsa.PublicKey) jose.JSONWebKey {
	return jose.JSONWebKey{Key: pub, KeyID: api.KeyThumbprint(pub), Use: "sig", Algorithm: api.AssertionAlg}
}

// GrantTypes are what every client may use.
var GrantTypes = []string{api.GrantDevice, api.GrantClientCredentials}

// AuthMethod is how every client authenticates.
const AuthMethod = "private_key_jwt"

// GetClient returns the client with an id.
func (o *OAuth) GetClient(ctx context.Context, id string) (oauth2.Client, error) {
	if id == api.PersonClientID {
		return personClient, nil
	}
	var raw []byte
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT public_key FROM clients WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, oauth2.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
	if err != nil {
		return nil, err
	}
	return &oauth2.DefaultJARClient{
		DefaultClient:           &oauth2.DefaultClient{ID: id, GrantTypes: GrantTypes, Scopes: []string{api.ScopeHost}},
		TokenEndpointAuthMethod: AuthMethod, TokenEndpointAuthSigningAlg: api.AssertionAlg,
		JSONWebKeys: &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{PublicJWK(pub)}},
	}, nil
}

// CreateClient is not offered: RegisterClient is how a client is made.
func (o *OAuth) CreateClient(context.Context, oauth2.Client) error { return errNotOffered }

// UpdateClient is not offered.
func (o *OAuth) UpdateClient(context.Context, string, oauth2.Client) error { return errNotOffered }

// DeleteClient is not offered.
func (o *OAuth) DeleteClient(context.Context, string) error { return errNotOffered }

// ClientAssertionJWTValid returns ErrJTIKnown if a client has used an
// assertion already.
func (o *OAuth) ClientAssertionJWTValid(ctx context.Context, clientID, jti string) error {
	var n int
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM used_assertions WHERE hash = ?`, secret.Hash(clientID+"\n"+jti)).Scan(&n)
	if err == nil && n > 0 {
		return oauth2.ErrJTIKnown
	}
	return err
}

// SetClientAssertionJWT records that a client has used an assertion.
func (o *OAuth) SetClientAssertionJWT(ctx context.Context, clientID, jti string, exp time.Time) error {
	// A minute more covers any allowance for clocks.
	return o.s.used(ctx, secret.Hash(clientID+"\n"+jti), exp.Add(time.Minute), oauth2.ErrJTIKnown)
}

// grant is what is stored of a request.
type grant struct {
	ID        string                 `json:"id"`
	At        time.Time              `json:"at"`
	Requested []string               `json:"requested"`
	Granted   []string               `json:"granted"`
	Form      url.Values             `json:"form"`
	Session   *oauth2.DefaultSession `json:"session"`
}

// unstored are the parameters of a request that are codes or credentials.
// The library keeps the user code in the form of a request once a person has
// answered it.
var unstored = []string{"user_code", "device_code", "client_assertion", "client_secret"}

func grantOf(r oauth2.Requester) (string, error) {
	session, ok := r.GetSession().(*oauth2.DefaultSession)
	if !ok {
		return "", fmt.Errorf("cannot store a session of type %T", r.GetSession())
	}
	form := maps.Clone(r.GetRequestForm())
	for _, k := range unstored {
		delete(form, k)
	}
	return toJSON(grant{ID: r.GetID(), At: r.GetRequestedAt(), Requested: r.GetRequestedScopes(), Granted: r.GetGrantedScopes(),
		Form: form, Session: session}), nil
}

func (o *OAuth) request(ctx context.Context, clientID, stored string, session oauth2.Session) (*oauth2.Request, error) {
	client, err := o.GetClient(ctx, clientID)
	if err != nil {
		return nil, err
	}
	g := grant{Session: &oauth2.DefaultSession{}}
	if into, ok := session.(*oauth2.DefaultSession); ok && into != nil {
		*into = oauth2.DefaultSession{}
		g.Session = into
	}
	if err := json.Unmarshal([]byte(stored), &g); err != nil {
		return nil, err
	}
	r := oauth2.NewRequest()
	r.ID, r.RequestedAt, r.Client, r.RequestedScope, r.GrantedScope, r.Form, r.Session = g.ID, g.At, client, g.Requested, g.Granted, g.Form, g.Session
	return r, nil
}

// CreateAccessTokenSession stores an access token.
func (o *OAuth) CreateAccessTokenSession(ctx context.Context, signature string, r oauth2.Requester) error {
	g, err := grantOf(r)
	if err != nil {
		return err
	}
	_, err = o.s.conn(ctx).ExecContext(ctx, `INSERT INTO access_tokens (signature, request_id, client_id, expires_at, request) VALUES (?,?,?,?,?)`,
		signature, r.GetID(), r.GetClient().GetID(), millis(r.GetSession().GetExpiresAt(oauth2.AccessToken)), g)
	return err
}

// GetAccessTokenSession finds an access token.
func (o *OAuth) GetAccessTokenSession(ctx context.Context, signature string, session oauth2.Session) (oauth2.Requester, error) {
	var client, stored string
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT client_id, request FROM access_tokens WHERE signature = ?`, signature).Scan(&client, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, oauth2.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return o.request(ctx, client, stored, session)
}

// DeleteAccessTokenSession ends an access token.
func (o *OAuth) DeleteAccessTokenSession(ctx context.Context, signature string) error {
	_, err := o.s.conn(ctx).ExecContext(ctx, `DELETE FROM access_tokens WHERE signature = ?`, signature)
	return err
}

// RevokeAccessToken ends the access tokens of a request.
func (o *OAuth) RevokeAccessToken(ctx context.Context, requestID string) error {
	_, err := o.s.conn(ctx).ExecContext(ctx, `DELETE FROM access_tokens WHERE request_id = ?`, requestID)
	return err
}

// statusColumn is the status of a device code as the library sees it. A
// person's approval counts while the host is there and not revoked, also if it
// waits for staff: such a host gets its tokens, and the API holds it back until
// they approve it. If the host is gone, staff turned it down or nobody approved
// it in time. A command-line tool's code has no host.
var statusColumn = fmt.Sprintf(`CASE WHEN d.status != %d OR d.client_id = '`+api.PersonClientID+`' THEN d.status ELSE
	CASE WHEN (SELECT state FROM hosts WHERE client_id = d.client_id) IN ('%s', '%s') THEN %d ELSE %d END END`,
	oauth2.DeviceAuthorizeStatusApproved, StateActive, StateAwaiting, oauth2.DeviceAuthorizeStatusApproved, oauth2.DeviceAuthorizeStatusDenied)

// undecided is the condition that nobody has answered a request.
var undecided = fmt.Sprintf(`status IN (%d, %d) AND closed = 0`, oauth2.DeviceAuthorizeStatusNew, oauth2.DeviceAuthorizeStatusClaimed)

// CreateDeviceCodeSession stores a device code with its user code.
func (o *OAuth) CreateDeviceCodeSession(ctx context.Context, signature string, r oauth2.DeviceAuthorizeRequester) error {
	g, err := grantOf(r)
	if err != nil {
		return err
	}
	_, err = o.s.conn(ctx).ExecContext(ctx, `INSERT INTO device_codes (signature, user_signature, client_id, status, created_at, expires_at, request)
		VALUES (?,?,?,?,?,?,?)`, signature, r.GetUserCodeSignature(), r.GetClient().GetID(), r.GetStatus(),
		millis(o.s.now()), millis(r.GetSession().GetExpiresAt(oauth2.DeviceCode)), g)
	if isUnique(err) {
		return oauth2.ErrDuplicateUserCode
	}
	return err
}

func (o *OAuth) deviceCode(ctx context.Context, where, arg string, session oauth2.Session) (oauth2.DeviceAuthorizeRequester, error) {
	d := oauth2.NewDeviceAuthorizeRequest()
	var client, stored string
	var closed bool
	var polled, interval int64
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT signature, user_signature, client_id, `+statusColumn+`, closed, claimed_by, last_poll_at,
		poll_interval, slow_downs, request FROM device_codes d WHERE `+where, arg).Scan(&d.DeviceCodeSignature, &d.UserCodeSignature, &client,
		&d.Status, &closed, &d.ClaimSubject, &polled, &interval, &d.SlowDownCount, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, oauth2.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r, err := o.request(ctx, client, stored, session)
	if err != nil {
		return nil, err
	}
	d.Request, d.LastChecked, d.PollingInterval = *r, fromMillis(polled), time.Duration(interval)*time.Millisecond
	if closed {
		return d, oauth2.ErrInvalidatedDeviceCode
	}
	return d, nil
}

// GetDeviceCodeSession finds the request that a host polls for.
func (o *OAuth) GetDeviceCodeSession(ctx context.Context, signature string, session oauth2.Session) (oauth2.DeviceAuthorizeRequester, error) {
	return o.deviceCode(ctx, `signature = ?`, signature, session)
}

// GetDeviceCodeSessionByUserCode finds the request that a person was shown.
func (o *OAuth) GetDeviceCodeSessionByUserCode(ctx context.Context, signature string, session oauth2.Session) (oauth2.DeviceAuthorizeRequester, error) {
	return o.deviceCode(ctx, `user_signature = ?`, signature, session)
}

// UpdateDeviceCodeSession records a poll. The library makes every other change
// with the methods below.
func (o *OAuth) UpdateDeviceCodeSession(ctx context.Context, signature string, r oauth2.DeviceAuthorizeRequester) error {
	return o.UpdateDeviceCodeSessionPolling(ctx, signature, r)
}

// UpdateDeviceCodeSessionPolling records a poll.
func (o *OAuth) UpdateDeviceCodeSessionPolling(ctx context.Context, signature string, r oauth2.DeviceAuthorizeRequester) error {
	var interval time.Duration
	var slowDowns int
	if p, ok := r.(oauth2.DeviceAuthorizePollingRequester); ok {
		interval, slowDowns = p.GetPollingInterval(), p.GetSlowDownCount()
	}
	_, err := o.s.conn(ctx).ExecContext(ctx, `UPDATE device_codes SET last_poll_at = ?, poll_interval = ?, slow_downs = ? WHERE signature = ?`,
		millis(r.GetLastChecked()), interval.Milliseconds(), slowDowns, signature)
	return err
}

// decided says why a change that needs an undecided request touched none.
func (o *OAuth) decided(ctx context.Context, signature string) error {
	var n int
	err := o.s.conn(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM device_codes WHERE signature = ?`, signature).Scan(&n)
	switch {
	case err != nil:
		return err
	case n == 0:
		return oauth2.ErrNotFound
	}
	return oauth2.ErrDeviceAuthorizeDecided
}

// DecideDeviceCodeSession records a person's answer, if it is the first.
func (o *OAuth) DecideDeviceCodeSession(ctx context.Context, signature string, r oauth2.DeviceAuthorizeRequester) error {
	g, err := grantOf(r)
	if err != nil {
		return err
	}
	res, err := o.s.conn(ctx).ExecContext(ctx, `UPDATE device_codes SET status = ?, expires_at = ?, request = ? WHERE signature = ? AND `+undecided,
		r.GetStatus(), millis(r.GetSession().GetExpiresAt(oauth2.DeviceCode)), g, signature)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return o.decided(ctx, signature)
}

// ClaimDeviceCodeSession binds a user code to the first person to use it.
func (o *OAuth) ClaimDeviceCodeSession(ctx context.Context, signature, subject string) error {
	res, err := o.s.conn(ctx).ExecContext(ctx, `UPDATE device_codes SET status = ?, claimed_by = ? WHERE signature = ? AND claimed_by IN ('', ?) AND `+undecided,
		oauth2.DeviceAuthorizeStatusClaimed, subject, signature, subject)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var by string
	err = o.s.conn(ctx).QueryRowContext(ctx, `SELECT claimed_by FROM device_codes WHERE signature = ? AND `+undecided, signature).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		return o.decided(ctx, signature)
	}
	return errors.Join(err, oauth2.ErrUserCodeClaimed)
}

// InvalidateDeviceCodeSession closes a device code when it is redeemed.
func (o *OAuth) InvalidateDeviceCodeSession(ctx context.Context, signature string) error {
	res, err := o.s.conn(ctx).ExecContext(ctx, `UPDATE device_codes SET closed = 1 WHERE signature = ? AND closed = 0`, signature)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if err := o.decided(ctx, signature); !errors.Is(err, oauth2.ErrDeviceAuthorizeDecided) {
		return err
	}
	return oauth2.ErrInvalidatedDeviceCode
}

// What follows belongs to grants that are not offered. The library asks for
// the methods, and looks for a refresh token when it does not know a token.

// CreateAuthorizeCodeSession is not offered.
func (o *OAuth) CreateAuthorizeCodeSession(context.Context, string, oauth2.Requester) error {
	return errNotOffered
}

// GetAuthorizeCodeSession finds nothing.
func (o *OAuth) GetAuthorizeCodeSession(context.Context, string, oauth2.Session) (oauth2.Requester, error) {
	return nil, oauth2.ErrNotFound
}

// InvalidateAuthorizeCodeSession is not offered.
func (o *OAuth) InvalidateAuthorizeCodeSession(context.Context, string) error { return errNotOffered }

// CreateRefreshTokenSession is not offered.
func (o *OAuth) CreateRefreshTokenSession(context.Context, string, string, oauth2.Requester) error {
	return errNotOffered
}

// GetRefreshTokenSession finds nothing.
func (o *OAuth) GetRefreshTokenSession(context.Context, string, oauth2.Session) (oauth2.Requester, error) {
	return nil, oauth2.ErrNotFound
}

// DeleteRefreshTokenSession has nothing to delete.
func (o *OAuth) DeleteRefreshTokenSession(context.Context, string) error { return nil }

// UpdateRefreshTokenSession is not offered.
func (o *OAuth) UpdateRefreshTokenSession(context.Context, string, oauth2.Requester) error {
	return errNotOffered
}

// RotateRefreshToken is not offered.
func (o *OAuth) RotateRefreshToken(context.Context, string, string) error { return errNotOffered }

// RevokeRefreshToken has nothing to revoke: there are none.
func (o *OAuth) RevokeRefreshToken(context.Context, string) error { return nil }
