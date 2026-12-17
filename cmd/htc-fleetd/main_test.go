package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, listen := range []string{addr, ":" + port, "0.0.0.0:" + port, "[::]:" + port} {
		client, url, err := local(&config.Config{Listen: listen, PublicURL: "https://fleet.example.org"})
		if err != nil {
			t.Fatal(err)
		}
		if err := healthcheck(t.Context(), client, url); err != nil {
			t.Errorf("%s: %v", listen, err)
		}
	}
	status = http.StatusServiceUnavailable
	if err := healthcheck(t.Context(), http.DefaultClient, srv.URL); err == nil {
		t.Error("a service that is not well passed")
	}
}

// With a certificate, the check goes to this machine and expects the public
// name.
func TestHealthcheckTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != "example.com" {
			t.Errorf("asked for %s", r.TLS.ServerName)
		}
	}))
	defer srv.Close()
	client, url, err := local(&config.Config{Listen: strings.TrimPrefix(srv.URL, "https://"), PublicURL: "https://example.com", TLSCertFile: "cert"})
	if err != nil {
		t.Fatal(err)
	}
	// The test server's certificate names example.com.
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("not an http.Transport")
	}
	test, _ := srv.Client().Transport.(*http.Transport)
	tr.TLSClientConfig = test.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = ""
	if err := healthcheck(t.Context(), client, url); err != nil {
		t.Error(err)
	}
}

// The configuration that packages install passes htc-fleetd check once it
// names a repository that is there.
func TestCheckShippedConf(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", "empty"}} {
		//nolint:gosec // the arguments are written here
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.org",
			"-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	data, err := os.ReadFile("../../packaging/htc-fleetd.conf")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := filepath.Abs("../../keys")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(data), "/usr/share/htc-fleet/keys", keys)
	text = strings.ReplaceAll(text, "https://git.example.org/example/fleet-configuration.git", repo)
	text = strings.ReplaceAll(text, "/etc/htc-fleetd/config.d", filepath.Join(dir, "config.d"))
	if text == string(data) || !strings.Contains(text, "FLEETD_REPOSITORY = "+repo) {
		t.Fatal("the sample changed; change the test")
	}
	file := filepath.Join(dir, "htc-fleetd.conf")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	if err := run([]string{"check", "-config", file}); err != nil {
		t.Error(err)
	}
	// The same with the audit reader on, which reads its security settings
	// from the same file.
	if err := os.WriteFile(file, []byte(text+"FLEETD_COMMAND_LISTEN_ADDR = :9618\nALLOW_AUDIT = auditd@pool.example.org\n"), 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	if err := run([]string{"check", "-config", file}); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(file, []byte(text+"FLEETD_SESSION_LIFETIME = 31 * 24 * $(HOUR)\n"), 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	if err := run([]string{"check", "-config", file}); err == nil || !strings.Contains(err.Error(), "FLEETD_SESSION_LIFETIME") {
		t.Errorf("a bad setting passed: %v", err)
	}
	// check also checks the audit reader's settings, which the JSON form
	// reads from another file.
	conf := map[string]any{
		"public_url": "https://fleet.example.org", "data_dir": filepath.Join(dir, "data"),
		"oidc":         map[string]any{"issuer": "https://idp.example.org", "client_id": "x", "staff_groups": []string{"s"}},
		"git":          map[string]any{"repository": repo},
		"release_keys": []string{filepath.Join(keys, "ci.pub")},
		"audit":        map[string]any{"read_address": ":9618", "condor_config": filepath.Join(dir, "none")},
	}
	b, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "htc-fleetd.json")
	if err := os.WriteFile(file, b, 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	if err := run([]string{"check", "-config", file}); err == nil || !strings.Contains(err.Error(), "audit.condor_config") {
		t.Errorf("the audit reader's settings were not checked: %v", err)
	}
	delete(conf, "audit")
	if b, err = json.Marshal(conf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	if err := run([]string{"check", "-config", file}); err != nil {
		t.Error(err)
	}
}

// convert-config wants one file that is there. The config package tests what it prints.
func TestConvertConfigArgs(t *testing.T) {
	if err := run([]string{"convert-config"}); err == nil {
		t.Error("converted nothing")
	}
	if err := run([]string{"convert-config", filepath.Join(t.TempDir(), "none.json")}); err == nil {
		t.Error("converted a file that is not there")
	}
}
