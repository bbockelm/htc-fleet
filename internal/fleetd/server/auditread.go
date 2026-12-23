package server

import (
	"context"
	"fmt"
	"net"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/authz"
	condorconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"golang.org/x/net/netutil"
)

// auditReader serves the journal to HTCondor's audit collector, with the
// command AUDIT_READ and no other. Who may read it is decided by HTCondor's
// configuration: ALLOW_AUDIT_FLEETD or ALLOW_AUDIT, or, without those, the
// level DAEMON.
type auditReader struct{ srv *cedarserver.Server }

// auditSecurity is how the reader authenticates and authorizes, from cfg.
func auditSecurity(cfg *condorconfig.Config) (*security.SecurityConfig, *authz.Policy, error) {
	sec, err := htcondor.GetServerSecurityConfig(cfg, commands.AUDIT_READ, "DAEMON")
	if err != nil {
		return nil, nil, fmt.Errorf("the audit reader's security settings: %w", err)
	}
	// A server presents no token, and the token directory is the collectors'.
	sec.Token, sec.TokenFile, sec.TokenDir = "", "", ""
	current := func() *condorconfig.Config { return cfg }
	sec.SciTokensMapper = htcondor.SciTokensMapper(current)
	sec.TokenRevoked = htcondor.TokenRevocationCheck(current)
	policy, err := authz.NewPolicy(cfg, config.Subsystem)
	if err != nil {
		return nil, nil, fmt.Errorf("the audit reader's authorization: %w", err)
	}
	return sec, policy, nil
}

// CheckAuditReader reports whether the audit reader that cfg describes could
// serve. It is nil if cfg has none.
func CheckAuditReader(cfg *config.Config) error {
	if cfg.Audit.ReadAddress == "" {
		return nil
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		return err
	}
	_, _, err = auditSecurity(cc)
	return err
}

func newAuditReader(cfg *condorconfig.Config, journal *audit.Journal) (*auditReader, error) {
	sec, policy, err := auditSecurity(cfg)
	if err != nil {
		return nil, err
	}
	srv := cedarserver.New(sec)
	srv.SecurityConfigForCommand = func(int) *security.SecurityConfig { return sec }
	srv.HandshakeDeadline = htcondor.TCPSessionDeadline(cfg)
	srv.Authorizer = policy.Authorize
	srv.Audit = journal.Record // who read it, and who was refused
	audit.NewReadServer(journal, audit.DefaultMaxReaders).Register(srv, func() *authz.Policy { return policy })
	return &auditReader{srv: srv}, nil
}

// maxAuditConns is how many connections may be open, with or without a
// reader on them.
const maxAuditConns = 64

// serve answers on ln until ctx ends.
func (a *auditReader) serve(ctx context.Context, ln net.Listener) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	_ = a.srv.Serve(ctx, netutil.LimitListener(ln, maxAuditConns))
}
