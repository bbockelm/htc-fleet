package store

import (
	"context"
	"testing"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/htcondor/htc-fleet/api"
)

// A request that nobody answered goes after a day. A tool's is no machine's
// and lapses unrecorded; a machine's that does not say what it is called is
// recorded all the same; neither keeps the rest from going.
func TestLapsedRequestsArePruned(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	expires := millis(x.at.Add(15 * time.Minute))
	add := func(signature, client string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			_, err := x.conn(ctx).ExecContext(ctx, `INSERT INTO device_codes (signature, user_signature, client_id, status, created_at, expires_at, request)
				VALUES (?,?,?,?,?,?,'{}')`, signature, "u"+signature, client, oauth2.DeviceAuthorizeStatusNew, millis(x.at), expires)
			return signature, err
		}
	}
	noErr(t, x.AskTool(ctx, Source{Address: "192.0.2.1"}, EnrollLimits{MaxPerSource: 5, MaxTotal: 5}, add("tool", api.PersonClientID)))
	_, err := x.db.ExecContext(ctx, `INSERT INTO clients (id, public_key, source_net, created_at) VALUES ('nameless', x'00', '[]', ?)`, millis(x.at))
	noErr(t, err)
	noErr(t, x.InTx(ctx, func(ctx context.Context) error {
		_, err := add("machine", "nameless")(ctx)
		return err
	}))
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: 1000 * time.Hour, Trail: time.Hour}
	for _, after := range []time.Duration{24*time.Hour + 16*time.Minute, 30 * 24 * time.Hour} {
		x.at = x.at.Add(after)
		noErr(t, x.Prune(ctx, keep))
		var n int
		noErr(t, x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_codes`).Scan(&n))
		if n != 0 {
			t.Errorf("after %v, %d requests are left", after, n)
		}
		log, err := x.AuditLog(ctx, AuditFilter{Events: []string{EnrollmentLapsed.Name}, Limit: 10})
		noErr(t, err)
		if len(log) != 1 || log[0].Detail != `It was "", from .` {
			t.Errorf("after %v: %+v", after, log)
		}
	}
}
