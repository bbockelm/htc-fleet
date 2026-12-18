package server

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/audit"
	condorconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// journaled returns the events in the journal by the number of their entry.
func journaled(t *testing.T, dataDir string) map[int64]string {
	t.Helper()
	r, err := audit.NewReader(journalPath(dataDir), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	out := map[int64]string{}
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		name, _ := l.Ad.EvaluateAttrString(audit.AttrType)
		if !strings.HasPrefix(name, "app.") {
			continue
		}
		d, err := l.Ad.EvaluateAttr(audit.AttrDetails).ClassAdValue()
		if err != nil {
			t.Fatal(err)
		}
		n, ok := d.EvaluateAttrInt(entryField)
		if _, twice := out[n]; twice || !ok {
			t.Errorf("entry %d is there twice, or has no number", n)
		}
		out[n] = strings.TrimPrefix(name, "app.")
	}
}

// table returns the same of the audit log.
func (f *fleet) table() map[int64]string {
	f.t.Helper()
	out := map[int64]string{}
	for _, e := range f.audit(store.AuditFilter{Source: "service"}) {
		out[e.ID] = e.Event
	}
	return out
}

func TestJournal(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	stan := f.staff()
	h := f.joined(f.owner(), "one")
	if _, err := h.PoolToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	stan.post("/machines/"+h.Token.HostID+"/suspended", map[string]any{"suspended": true})
	same := func() {
		t.Helper()
		table := f.table()
		eventually(t, "the journal to have every entry", func() bool { return len(journaled(t, f.cfg.DataDir)) >= len(table) })
		if got := journaled(t, f.cfg.DataDir); !maps.Equal(got, table) {
			t.Errorf("the journal has %v, want %v", got, table)
		}
	}
	same()
	names := slices.Collect(maps.Values(f.table()))
	for _, want := range []string{"fleet.session.started", "fleet.enrollment.started", "fleet.machine.authorized", "fleet.enrollment.finished",
		"fleet.token.minted", "fleet.machine.suspended", "fleet.configuration.accepted"} {
		if !slices.Contains(names, want) {
			t.Errorf("there is no %s", want)
		}
	}
	// The process dies after a change and before it is in the journal.
	f.stop()
	st, err := store.Open(filepath.Join(f.cfg.DataDir, "fleet.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	mark, err := st.Journaled(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetLabel(t.Context(), store.Service, h.Token.HostID, "other"); err != nil {
		t.Fatal(err)
	}
	// And another time after the journal was written, and before that was
	// noted.
	if mark.Seq < 5 {
		t.Fatalf("%+v", mark)
	}
	mark.Entry, mark.Seq = mark.Entry-2, mark.Seq-2
	if err := errors.Join(st.SetJournaled(t.Context(), mark), st.Close()); err != nil {
		t.Fatal(err)
	}
	f.start()
	same()
}

// The details of an entry are typed in the journal.
func TestJournalDetails(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	h := f.joined(f.owner(), "one")
	if _, err := h.PoolToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.journal.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := audit.NewReader(journalPath(f.cfg.DataDir), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for {
		l, err := r.Next()
		if err != nil {
			t.Fatal("there is no minted token: ", err)
		}
		if name, _ := l.Ad.EvaluateAttrString(audit.AttrType); name != "app.fleet.token.minted" {
			continue
		}
		actor, _ := l.Ad.EvaluateAttrString(audit.AttrActor)
		target, _ := l.Ad.EvaluateAttrString(audit.AttrTarget)
		d, _ := l.Ad.EvaluateAttr(audit.AttrDetails).ClassAdValue()
		life, ok := d.EvaluateAttrInt("Lifetime")
		id, _ := d.EvaluateAttrString("Id")
		if actor != "machine:"+h.Token.HostID || target != h.Token.HostID || !ok || life <= 0 || id == "" {
			t.Errorf("%s", l.Raw)
		}
		return
	}
}

func TestJournalReplaced(t *testing.T) {
	f := newFleet(t)
	f.owner()
	f.stop()
	if err := os.RemoveAll(filepath.Dir(journalPath(f.cfg.DataDir))); err != nil {
		t.Fatal(err)
	}
	f.start()
	log := f.audit(store.AuditFilter{Events: []string{"fleet.audit.journal_cut"}})
	if len(log) != 1 || log[0].Outcome != store.Failure {
		t.Fatalf("%+v", log)
	}
	eventually(t, "the new journal to say so", func() bool { return journaled(t, f.cfg.DataDir)[log[0].ID] == "fleet.audit.journal_cut" })
	f.stop()
	f.start()
	if log := f.audit(store.AuditFilter{Events: []string{"fleet.audit.journal_cut"}}); len(log) != 1 {
		t.Errorf("said %d times", len(log))
	}
}

// Staff see when the journal cannot be written.
func TestJournalFails(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	if err := f.srv.journal.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.journal.journal.Close(); err != nil {
		t.Fatal(err)
	}
	f.owner()
	if err := f.srv.journal.sync(t.Context()); err == nil {
		t.Fatal("it was written")
	}
	var p webAuditPage
	stan.get("/audit", &p)
	if p.Behind == 0 || p.Problem == "" {
		t.Errorf("behind %d: %q", p.Behind, p.Problem)
	}
	// Nothing is lost: it is there after the next start.
	table := f.table()
	f.stopBroken()
	f.start()
	eventually(t, "the journal to catch up", func() bool {
		got := journaled(t, f.cfg.DataDir)
		for id, name := range table {
			if got[id] != name {
				return false
			}
		}
		return true
	})
}

const htcondorConfig = `
SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS
ALLOW_READ = *
`

// fleetdConf is the rest of a configuration of htc-fleetd in HTCondor's
// language, for the audit reader's settings to be part of.
func fleetdConf(t *testing.T) string {
	t.Helper()
	k, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return `FLEETD_URL = https://fleet.example.org
SPOOL = data
FLEETD_OAUTH2_ISSUER = https://idp.example.org
FLEETD_OAUTH2_CLIENT_ID = x
FLEETD_STAFF_GROUPS = s
FLEETD_REPOSITORY = /repo
FLEETD_COMMAND_LISTEN_ADDR = 127.0.0.1:0
FLEET_RELEASE_KEYS = ` + release.FormatPublicKey(k.PublicKey()) + "\n"
}

// auditConfig is the audit reader's configuration, given as the file
// audit.condor_config of the JSON form, or as part of the condor form.
func auditConfig(t *testing.T, condorForm bool, text string) *condorconfig.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{Audit: config.Audit{CondorConfig: filepath.Join(dir, "condor_config")}}
	if condorForm {
		text = fleetdConf(t) + text
		cfg.Audit.CondorConfig = filepath.Join(dir, "htc-fleetd.conf")
	}
	if err := os.WriteFile(cfg.Audit.CondorConfig, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if condorForm {
		var err error
		if cfg, err = config.Load(cfg.Audit.CondorConfig); err != nil {
			t.Fatal(err)
		}
		if err := CheckAuditReader(cfg); err != nil {
			t.Fatal(err)
		}
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

func TestAuditRead(t *testing.T) {
	for name, c := range map[string]struct {
		config, may, not string
		condorForm       bool
	}{
		"ALLOW_AUDIT":             {"ALLOW_AUDIT = auditor@pool\nALLOW_DAEMON = daemon@pool\n", "auditor@pool", "daemon@pool", false},
		"ALLOW_AUDIT_FLEETD":      {"ALLOW_AUDIT_FLEETD = auditor@pool\nALLOW_AUDIT = other@pool\n", "auditor@pool", "other@pool", false},
		"without it, the daemons": {"ALLOW_DAEMON = daemon@pool\n", "daemon@pool", "auditor@pool", false},
		"htc-fleetd.conf":         {"ALLOW_AUDIT_FLEETD = auditor@pool\nALLOW_AUDIT = other@pool\n", "auditor@pool", "other@pool", true},
		"htc-fleetd.conf, scoped": {"FLEETD.ALLOW_AUDIT = auditor@pool\nALLOW_DAEMON = daemon@pool\n", "auditor@pool", "daemon@pool", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.owner()
			if err := f.srv.journal.sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			r, err := newAuditReader(auditConfig(t, c.condorForm, htcondorConfig+c.config), f.srv.journal.journal)
			if err != nil {
				t.Fatal(err)
			}
			cache := security.NewSessionCache()
			r.srv.SecurityConfig.SessionCache = cache
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			done := make(chan struct{})
			go func() { r.serve(ctx, ln); close(done) }()
			defer func() { cancel(); <-done }()
			read := func(who string) (lines []string, err error) {
				minted, err := security.MintClaimSession(cache, security.MintClaimOptions{Sinful: "<127.0.0.1:1>", PeerFQU: who})
				if err != nil {
					t.Fatal(err)
				}
				own := security.NewSessionCache()
				id, err := security.ImportClaimSession(own, minted.ClaimID(), security.ClaimSessionOptions{PeerFQU: "fleetd@pool"})
				if err != nil {
					t.Fatal(err)
				}
				sec := &security.SecurityConfig{AuthMethods: []security.AuthMethod{security.AuthToken}, Authentication: security.SecurityOptional,
					CryptoMethods: []security.CryptoMethod{security.CryptoAES}, Encryption: security.SecurityOptional,
					Integrity: security.SecurityOptional, SessionID: id, SessionCache: own}
				err = audit.ReadRemote(ctx, ln.Addr().String(), sec, audit.ReadRequest{FromSeq: 1},
					audit.ReadCallbacks{Line: func(raw []byte) error { lines = append(lines, string(raw)); return nil }})
				return lines, err
			}
			lines, err := read(c.may)
			if err != nil || !strings.Contains(strings.Join(lines, ""), "app.fleet.session.started") {
				t.Errorf("%s got %d lines, %v", c.may, len(lines), err)
			}
			if lines, err := read(c.not); err == nil || len(lines) != 0 {
				t.Errorf("%s got %d lines, %v", c.not, len(lines), err)
			}
		})
	}
}

// Without settings there is no listener, and with bad ones no start.
func TestAuditReadSettings(t *testing.T) {
	f := newFleet(t)
	if f.srv.reader != nil {
		t.Error("the journal is served")
	}
	cfg := &config.Config{Audit: config.Audit{ReadAddress: ":9618", CondorConfig: filepath.Join(t.TempDir(), "none")}}
	if err := CheckAuditReader(cfg); err == nil || !strings.Contains(err.Error(), "audit.condor_config") {
		t.Errorf("checked without HTCondor's configuration: %v", err)
	}

}

// The audit reader presents no token: the token directory of FLEETD is the
// collectors'.
func TestAuditReaderHasNoToken(t *testing.T) {
	tokens := t.TempDir()
	must(t, os.WriteFile(filepath.Join(tokens, "collector"), []byte("x.y.z\n"), 0o600))
	cc := auditConfig(t, true, "FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm.example.org\n"+
		"FLEETD.SEC_TOKEN_DIRECTORY = "+tokens+"\nSEC_TOKEN_DIRECTORY = "+tokens+"\n"+
		"SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS, SCITOKENS\nSCITOKENS_FILE = "+filepath.Join(tokens, "collector")+"\n")
	sec, _, err := auditSecurity(cc)
	if err != nil {
		t.Fatal(err)
	}
	if sec.Token != "" || sec.TokenFile != "" || sec.TokenDir != "" {
		t.Errorf("token %q, file %q, directory %q", sec.Token, sec.TokenFile, sec.TokenDir)
	}
}
