package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/htcondor/htc-fleet/api"
)

// People's command-line tools are one public client, api.PersonClientID. Its
// requests and tokens are stored as hosts' are, and the client has a row of
// its own in clients for them, without a key. Nothing makes a host of it.

// toolClient is the client of people's command-line tools.
type toolClient struct{ *oauth2.DefaultJARClient }

// GetEffectiveLifespan gives access tokens api.PersonTokenLife.
func (toolClient) GetEffectiveLifespan(gt oauth2.GrantType, tt oauth2.TokenType, fallback time.Duration) time.Duration {
	if gt == oauth2.GrantTypeDeviceCode && tt == oauth2.AccessToken {
		return api.PersonTokenLife
	}
	return fallback
}

var personClient oauth2.Client = toolClient{&oauth2.DefaultJARClient{
	DefaultClient: &oauth2.DefaultClient{ID: api.PersonClientID, Public: true,
		GrantTypes: []string{api.GrantDevice}, Scopes: []string{api.ScopePerson}},
	TokenEndpointAuthMethod: "none",
}}

func addPersonClient(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `INSERT INTO clients (id, public_key, source_net, created_at) VALUES (?, x'', '[]', 0)
		ON CONFLICT DO NOTHING`, api.PersonClientID)
	return err
}

// ToolLogin is a command-line tool's request to read as a person.
type ToolLogin struct {
	Signature string // of the device code
	SourceIP  string
	Status    oauth2.DeviceAuthorizeStatus
	Closed    bool // redeemed
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Open reports whether the request can still be answered.
func (l *ToolLogin) Open(now time.Time) bool {
	return !l.Closed && now.Before(l.ExpiresAt) &&
		(l.Status == oauth2.DeviceAuthorizeStatusNew || l.Status == oauth2.DeviceAuthorizeStatusClaimed)
}

// AskTool records a command-line tool's request, which add stores, unless
// there are too many open ones.
func (s *Store) AskTool(ctx context.Context, src Source, lim EnrollLimits, add func(context.Context) (signature string, err error)) error {
	return s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		open := undecided + " AND expires_at > ? AND client_id = '" + api.PersonClientID + "'"
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_codes WHERE `+open, millis(s.now())).Scan(&n); err != nil || n >= lim.MaxTotal {
			return errors.Join(err, ErrTooMany)
		}
		if full, err := src.full(ctx, t, "device_codes", open, lim.MaxPerSource, millis(s.now())); err != nil || full {
			return errors.Join(err, ErrTooMany)
		}
		signature, err := add(ctx)
		if err != nil {
			return err
		}
		return execOne(ctx, t, ErrNotFound, `UPDATE device_codes SET source_ip = ?, source_net = ? WHERE signature = ?`,
			src.Address, toJSON(src.Networks), signature)
	})
}

// ToolLoginByUserCode finds a command-line tool's request by the signature of
// its user code. A host's request is not one.
func (s *Store) ToolLoginByUserCode(ctx context.Context, signature string) (*ToolLogin, error) {
	var l ToolLogin
	var created, expires int64
	err := s.conn(ctx).QueryRowContext(ctx, `SELECT signature, source_ip, status, closed, created_at, expires_at
		FROM device_codes WHERE user_signature = ? AND client_id = ?`, signature, api.PersonClientID).
		Scan(&l.Signature, &l.SourceIP, &l.Status, &l.Closed, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	l.CreatedAt, l.ExpiresAt = fromMillis(created), fromMillis(expires)
	return &l, nil
}

// ApproveTool marks a command-line tool's request as approved.
func ApproveTool(r oauth2.DeviceAuthorizeRequester) {
	r.SetStatus(oauth2.DeviceAuthorizeStatusApproved)
	r.GrantScope(api.ScopePerson)
}
