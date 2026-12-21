// Package demo runs the fleet service on one machine: with an identity
// provider that asks for no password, and a git repository holding a small
// release signed with a key made on the spot.
package demo

import (
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/demo/idp"
	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/server"
	"github.com/bbockelm/htc-fleet/release"
)

// Options are the demo's settings.
type Options struct {
	Dir       string // where everything goes; kept between runs
	Listen    string // for the service
	IDPListen string
	// PublicURL is where browsers and hosts reach the service. It defaults to
	// localhost at the port of Listen, and may be http.
	PublicURL string
	// TLSCertFile and TLSKeyFile, if set, make the service https, as hosts
	// need it; PublicURL then defaults to https.
	TLSCertFile, TLSKeyFile string
	ReadyFile               string // gets a Ready, in JSON, once everything is up
	ZygoteDir               string
	// ReleaseKeys are files of other release keys to trust, such as the
	// one that signed the update beside the builds.
	ReleaseKeys []string
	Machines    int // pretend ones
	Installer   func(server.InstallerParams) ([]byte, error)
	Out         io.Writer
	Logger      *slog.Logger
}

// Ready is what a test needs to know about a running demo.
type Ready struct {
	URL        string   `json:"url"`
	Issuer     string   `json:"issuer"`
	Dir        string   `json:"dir"`
	Repository string   `json:"repository"`
	ReleaseKey string   `json:"release_key_file"` // public
	SigningKey string   `json:"signing_key_file"`
	People     []string `json:"people"`
}

// The people who can sign in. Any other name may be typed, and is an
// outsider.
var people = []idp.User{
	{Sub: "olive", Name: "Olive Owner", Note: "may add machines", Groups: []string{"fleet-members", "olive-lab"}},
	{Sub: "stan", Name: "Stan Staff", Note: "runs the fleet", Groups: []string{"fleet-staff"}},
	// The provider sends Otto's groups under a name that the service does
	// not read, as some do.
	{Sub: "otto", Name: "Otto Outsider", Note: "is in no group, so staff must approve his machines",
		Claims: map[string]any{"isMemberOf": []string{"fleet-members"}}},
	// Ida's provider puts her groups only in the ID token, as some do.
	{Sub: "ida", Name: "Ida Idtoken", Note: "may add machines; her groups come in the ID token",
		IDTokenClaims: map[string]any{"groups": []string{"fleet-members"}}},
}

// Run runs the demo until ctx ends.
func Run(ctx context.Context, o Options) error {
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", o.Listen)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	idpLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", o.IDPListen)
	if err != nil {
		return err
	}
	defer func() { _ = idpLn.Close() }()
	if o.PublicURL == "" {
		o.PublicURL = "http://localhost:" + port(ln)
		if o.TLSCertFile != "" {
			o.PublicURL = "https://localhost:" + port(ln)
		}
	}
	keyFile := filepath.Join(dir, "release-signing-key.pem")
	key, err := signingKey(keyFile)
	if err != nil {
		return err
	}
	repo := filepath.Join(dir, "configuration")
	if err := sampleRepository(ctx, repo, key); err != nil {
		return err
	}
	poolKey := filepath.Join(dir, "fleet-demo")
	if err := mint.CreateKey(poolKey); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	secretFile := filepath.Join(dir, "oidc-client-secret")
	clientSecret := secret.New()
	if err := os.WriteFile(secretFile, []byte(clientSecret+"\n"), 0o600); err != nil {
		return err
	}
	pub := keyFile + ".pub"
	if err := os.WriteFile(pub, []byte(release.FormatPublicKey(key.PublicKey())+"\n"), 0o600); err != nil {
		return err
	}
	issuer := "http://localhost:" + port(idpLn)
	cfg := &config.Config{
		PublicURL: o.PublicURL, Listen: o.Listen, TLSCertFile: o.TLSCertFile, TLSKeyFile: o.TLSKeyFile,
		DataDir: filepath.Join(dir, "data"), AllowPlainHTTP: true,
		OIDC: config.OIDC{Issuer: issuer, ClientID: "htc-fleetd-demo", ClientSecretFile: secretFile,
			StaffGroups: []string{"fleet-staff"}, EnrollGroups: []string{"fleet-members"}},
		Git:               config.Git{Repository: repo},
		ReleaseKeys:       append([]string{pub}, o.ReleaseKeys...),
		PoolTokens:        config.PoolTokens{Enabled: true, SigningKeyFile: poolKey, TrustDomain: "fleet-demo.test"},
		PublicLeaderboard: true,
		PublicMinMachines: 3,
		ZygoteDir:         o.ZygoteDir,
	}
	if err := cfg.Finish(); err != nil {
		return err
	}
	stopFleet, err := startFleet(ctx, &o, cfg, dir)
	if err != nil {
		return err
	}
	defer stopFleet()
	srv, err := server.New(ctx, cfg, server.Options{Logger: o.Logger, Installer: o.Installer, PollInterval: 2 * time.Second})
	if err != nil {
		return err
	}
	// The configuration is in force before the demo says that it is up.
	srv.Sync(ctx)
	provider := idp.New(idp.Config{Issuer: issuer, ClientID: cfg.OIDC.ClientID, ClientSecret: clientSecret,
		RedirectURI: cfg.PublicURL + "/login/callback", Users: people, EmailDomain: "example.org", Logger: o.Logger})
	idpSrv := &http.Server{Handler: provider.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = idpSrv.Serve(idpLn) }()
	defer func() { _ = idpSrv.Close() }()

	ready := Ready{URL: cfg.PublicURL, Issuer: issuer, Dir: dir, Repository: repo, ReleaseKey: pub, SigningKey: keyFile}
	for _, p := range people {
		ready.People = append(ready.People, p.Sub)
	}
	banner(o.Out, &ready)
	if o.ReadyFile != "" {
		if err := writeReady(o.ReadyFile, &ready); err != nil {
			return errors.Join(err, srv.Close())
		}
		defer func() { _ = os.Remove(o.ReadyFile) }()
	}
	return srv.Run(ctx, ln)
}

func port(ln net.Listener) string {
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	return p
}

// writeReady replaces the file whole, so a reader never sees part of it.
func writeReady(path string, r *Ready) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func banner(w io.Writer, r *Ready) {
	_, _ = fmt.Fprintf(w, `
htc-fleetd demo

  Open       %[1]s
  Sign in as olive (may add machines), stan (staff), otto (an outsider) or
  ida (may add machines, with her groups only in the ID token).

  Settings for a test host
    service URL          %[1]s
    release public key   %[2]s
    it must allow        ZYGOTE_ALLOWED_IMAGES = docker.io/library/busybox
                         (in a file in /etc/htc-zygote/config.d)

  Configuration repository   %[3]s  (branch main; commit there to change it)
  Release signing key        %[4]s
    htc-release sign -key %[4]s DIR > %[3]s/releases/NAME.json

  To offer htc-zygote itself, put htc-zygote-linux-ARCH files in a directory DIR,
    htc-release sign-update -key %[4]s -version VERSION -epoch 1 DIR > DIR/update.json
  and start the demo with -zygote-dir DIR.

  Everything is in %[5]s. Delete it to start over. Press Ctrl-C to stop.

`, r.URL, r.ReleaseKey, r.Repository, r.SigningKey, r.Dir)
}

// signingKey reads the demo's release key, making it the first time, in the
// format of htc-release keygen.
func signingKey(path string) (*mldsa.PrivateKey, error) {
	if data, err := os.ReadFile(path); err == nil { //nolint:gosec // in the demo's directory
		block, _ := pem.Decode(data)
		if block == nil {
			return nil, fmt.Errorf("%s is not a PEM file", path)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, ok := parsed.(*mldsa.PrivateKey)
		if err != nil || !ok {
			return nil, fmt.Errorf("%s is not an ML-DSA key", path)
		}
		return key, nil
	}
	key, err := release.GenerateKey()
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return key, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
}

// sampleRepository makes the configuration repository if it is not there.
func sampleRepository(ctx context.Context, dir string, key *mldsa.PrivateKey) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return nil
	}
	files := map[string][]byte{
		"fleet.conf": []byte("FLEET_DEFAULT_PROFILE = default\n"),
		"profiles/default.conf": []byte(`FLEET_DESCRIPTION = The sample release, for any machine.
FLEET_RELEASE = sample/1.0
greeting = hello
SETTABLE_ATTRS_OWNER = greeting, workers, accept_work
`),
		"profiles/next.conf": []byte(`FLEET_DESCRIPTION = The next version of the sample release, to try first.
FLEET_RELEASE = sample/1.1
log_level = debug
SETTABLE_ATTRS_OWNER = workers, accept_work, site
`),
	}
	for _, v := range []string{"1.0", "1.1"} {
		e, err := release.Sign(sampleRelease(v), key)
		if err != nil {
			return err
		}
		b, err := json.MarshalIndent(e, "", "  ")
		if err != nil {
			return err
		}
		files["releases/sample-"+v+".json"] = append(b, '\n')
	}
	for name, b := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=demo", "-c", "user.email=demo@example.org", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null",
			"commit", "-q", "-m", "Sample configuration"},
	} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // fixed arguments
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// image is busybox 1.37 for every architecture it is built for.
const image = "docker.io/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"

func ptr[T any](v T) *T { return &v }

// sampleRelease is two containers that print what they were told.
func sampleRelease(version string) *release.Release {
	const poolFile = "/run/token/pool"
	const loop = `while :; do cat /etc/sample/sample.conf; [ -f ` + poolFile + ` ] && echo "has a pool token"; sleep 30; done`
	r := &release.Release{
		Format: release.Format, Name: "sample", Version: version, Epoch: 1,
		Variables: map[string]release.Variable{
			"greeting":    {Type: "string", Description: "What the worker prints.", Default: ptr("hi"), Pattern: `[A-Za-z0-9 ,.!]{1,40}`},
			"workers":     {Type: "int", Description: "How many jobs it runs at a time.", Default: ptr("1"), Min: ptr(int64(1)), Max: ptr(int64(16))},
			"accept_work": {Type: "bool", Description: "Whether it takes new work.", Default: ptr("true")},
			"log_level":   {Type: "enum", Description: "How much it logs.", Default: ptr("info"), Enum: []string{"error", "info", "debug"}},
		},
		Networks: []release.Network{{Name: "sample", Driver: "bridge"}},
		Components: []release.Component{
			{
				Name: "worker", Image: image, Network: "sample", Command: []string{"sh", "-c", "trap 'exit 0' TERM; " + loop + " & wait"},
				Env:       map[string]string{"LOG_LEVEL": "{{log_level}}"},
				ConfigDir: "/etc/sample",
				Files: []release.File{{Path: "sample.conf", Reload: true,
					Template: "GREETING = {{greeting}}\nWORKERS = {{workers}}\nACCEPT_WORK = {{accept_work}}\n"}},
				TokenFile: poolFile, Reload: []string{"true"},
				Drain: []string{"true"}, Idle: []string{"true"}, DrainLimitSeconds: 30, StopTimeoutSeconds: 5,
			},
			{
				Name: "monitor", Image: image, Network: "none", After: []string{"worker"},
				Command:            []string{"sh", "-c", "trap 'exit 0' TERM; while :; do uptime; sleep 60; done & wait"},
				StopTimeoutSeconds: 5,
			},
		},
	}
	if version != "1.0" {
		// The next version asks for something new and takes a narrower greeting.
		r.Variables["site"] = release.Variable{Type: "string", Description: "Where the machine is, such as a building."}
		r.Variables["greeting"] = release.Variable{Type: "enum", Description: "What the worker prints.", Default: ptr("hello"), Enum: []string{"hello", "goodbye"}}
		r.Components[0].Files[0].Template += "SITE = {{site}}\n"
	}
	return r
}
