//go:build e2e && darwin

// Package mac installs the htc-mac package on this Mac, connects it to a
// fleet service, and runs the chtc-mac release on it, as a lab's Mac does.
// Without System Integrity Protection, as on GitHub's runners, it requires
// instead that the guard refuses to start and that the service hears why,
// unless the package's htc-mac is the build for tests (htc_mac_ci_sip_off).
// It changes the Mac for good: run it only on a machine made for the test,
// such as a CI runner.
//
//	E2E_MAC_PKG=dist/htc-mac.pkg go test -tags e2e -count=1 -v ./e2e/mac
package mac

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/e2e/fleettest"
	"github.com/bbockelm/htc-fleet/internal/fleetd/demo"
)

const (
	zygote        = "/usr/local/bin/htc-zygote"
	zygoteConfDir = "/private/etc/htc-zygote/config.d"
	zygoteCA      = "/private/etc/htc-zygote/e2e-ca.pem"
	condorConf    = "/opt/htc-mac/etc/condor_config"
	condorLog     = "/private/var/htc-mac/log"
	// The output of a process component.
	componentLogs = "/private/var/run/htc-zygote/logs/edu.wisc.chtc.htc-fleet."
	// What HTCondor needs to run here, and how long condor_master must stay up.
	condorUp = 30 * time.Second
)

func TestMacPackage(t *testing.T) {
	pkg := os.Getenv("E2E_MAC_PKG")
	if pkg == "" {
		t.Skip("E2E_MAC_PKG is not set. The test installs that package on this Mac, for good.")
	}
	protected := sipOn(t)
	dir := t.TempDir()
	releaseDir, components := chtcMac(t, dir)

	// The service, with https from a certificate authority of the test.
	ca, certFile, keyFile := fleettest.Certificates(t, dir)
	state := filepath.Join(dir, "demo")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	repository(t, state, releaseDir)
	ready := filepath.Join(dir, "ready.json")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- demo.Run(ctx, demo.Options{Dir: state, Listen: "127.0.0.1:0", IDPListen: "127.0.0.1:0", ReadyFile: ready,
			TLSCertFile: certFile, TLSKeyFile: keyFile, Out: io.Discard})
	}()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the service: %v", err)
		}
	})
	var r demo.Ready
	fleettest.Eventually(t, "the service", time.Minute, func() (bool, string) {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("the service ended: %v", err)
		default:
		}
		b, err := os.ReadFile(ready) //nolint:gosec // the test's own file
		return err == nil && json.Unmarshal(b, &r) == nil, fmt.Sprint(err)
	})
	f := fleettest.NewFleet(t, r.URL, ca)
	olive, stan := f.SignIn("olive"), f.SignIn("stan")

	// The package, and the agent connected to the service.
	sudo(t, 10*time.Minute, "installer", "-pkg", pkg, "-target", "/")
	trust(t, ca)
	sudo(t, 2*time.Minute, zygote, "install", "-service", r.URL, "-release-keys", r.ReleaseKey)
	fleettest.Eventually(t, "the agent", 2*time.Minute, func() (bool, string) {
		out, err := sudoTry(t, time.Minute, zygote, "status")
		return err == nil, out
	})
	id := fleettest.Enroll(t, olive, "CI Mac", "sudo", "-n", zygote, "enroll")
	machine := "/machines/" + id
	t.Cleanup(func() {
		if t.Failed() {
			diagnose(t, f, stan, machine)
		}
	})

	var m fleettest.Machine
	if !protected && !testBuild(t) {
		refusesWithoutSIP(t, stan, machine)
		return
	}

	// Every component runs, as the service hears it.
	fleettest.Eventually(t, "every component of chtc-mac running", 10*time.Minute, func() (bool, string) {
		stan.Get(machine, &m)
		return m.Running(components), m.Describe()
	})

	// HTCondor runs its daemons, and keeps running.
	var master int
	fleettest.Eventually(t, "condor_master starting condor_startd", 5*time.Minute, func() (bool, string) {
		log, _ := sudoTry(t, time.Minute, "cat", condorLog+"/MasterLog")
		master = pid(t, "condor_master")
		started := regexp.MustCompile(`Started DaemonCore process "[^"]*/condor_startd"`).MatchString(log)
		return started && master != 0 && pid(t, "condor_startd") != 0, f.Components(stan, machine) + "\n" + fleettest.LastLines(log, 10)
	})
	fleettest.Eventually(t, fmt.Sprintf("condor_master %d up for %s", master, condorUp), 2*condorUp+time.Minute, func() (bool, string) {
		now := pid(t, "condor_master")
		if now != master {
			t.Fatalf("condor_master %d is gone; now %d. %s", master, now, f.Components(stan, machine))
		}
		up := uptime(t, master)
		return up >= condorUp, fmt.Sprintf("up %s", up)
	})
	if who, err := sudoTry(t, time.Minute, "env", "CONDOR_CONFIG="+condorConf, "/opt/htc-mac/condor/bin/condor_who", "-daemons"); err == nil {
		t.Logf("condor_who -daemons:\n%s", who)
	} else {
		t.Errorf("condor_who: %v\n%s", err, who)
	}
	stan.Get(machine, &m)
	if !m.Running(components) {
		t.Errorf("after HTCondor started, the service hears: %s", m.Describe())
	}
	// The startd takes the jobs' directory: else it has a slot of nothing.
	if log, err := sudoTry(t, time.Minute, "cat", condorLog+"/StartLog"); err != nil {
		t.Errorf("StartLog: %v", err)
	} else if bad := regexp.MustCompile(`(?m)^.*(Execute path \(|stat\(\) failed on execute path).*$`).FindString(log); bad != "" {
		t.Errorf("the startd refuses the jobs' directory: %s", bad)
	}
}

// testBuild says whether the installed htc-mac is the build for tests, which
// runs jobs without System Integrity Protection.
func testBuild(t *testing.T) bool {
	t.Helper()
	out := run(t, time.Minute, "go", "version", "-m", "/opt/htc-mac/bin/htc-mac")
	yes := strings.Contains(out, "htc_mac_ci_sip_off")
	t.Logf("htc-mac is the build for tests: %v", yes)
	return yes
}

// chtcMac makes the chtc-mac release as a release does, and returns its
// directory and the names of its components.
func chtcMac(t *testing.T, dir string) (string, []string) {
	t.Helper()
	out := filepath.Join(dir, "chtc-mac")
	run(t, 2*time.Minute, "go", "build", "-o", filepath.Join(dir, "htc-release"), "../../cmd/htc-release")
	run(t, time.Minute, "python3", "../../spark/tools/release", "--mac", "--version", "e2e", "--epoch", "1", out)
	var r struct {
		Components []struct {
			Name string `json:"name"`
		} `json:"components"`
	}
	b, err := os.ReadFile(filepath.Join(out, "release.json")) //nolint:gosec // the test's own file
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil || len(r.Components) == 0 {
		t.Fatalf("the release: %v %s", err, b)
	}
	var names []string
	for _, c := range r.Components {
		names = append(names, c.Name)
	}
	return out, names
}

// repository makes the service's key, and its configuration repository with
// the release signed by that key, before the service starts.
func repository(t *testing.T, state, release string) {
	t.Helper()
	key := filepath.Join(state, "release-signing-key.pem")
	tool := filepath.Join(filepath.Dir(state), "htc-release")
	run(t, time.Minute, tool, "keygen", key)
	repo := filepath.Join(state, "configuration")
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	signed := run(t, time.Minute, tool, "sign", "-key", key, release)
	files := map[string]string{
		"releases/chtc-mac-e2e.json": signed,
		"fleet.conf":                 "FLEET_DEFAULT_PROFILE_MAC = mac\n",
		// No central manager is there; the startd runs without one.
		"profiles/mac.conf": "FLEET_DESCRIPTION = chtc-mac, for the test\nFLEET_RELEASE = chtc-mac/e2e\nCONDOR_HOST = 127.0.0.1\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "chtc-mac"}} {
		run(t, time.Minute, "git", append([]string{"-C", repo}, args...)...)
	}
}

// trust names the CA in AUTH_SSL_CLIENT_CAFILE, for htc-zygote.
func trust(t *testing.T, ca *x509.Certificate) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		zygoteCA:                       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})),
		zygoteConfDir + "/50-e2e.conf": "AUTH_SSL_CLIENT_CAFILE = " + zygoteCA + "\n",
	}
	for to, text := range files {
		from := filepath.Join(dir, filepath.Base(to))
		if err := os.WriteFile(from, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		sudo(t, time.Minute, "install", "-m", "644", "-o", "root", "-g", "wheel", from, to)
	}
}

// sipOn says whether System Integrity Protection is on, as csrutil says. On
// GitHub's runners it is off, and cannot be turned on.
func sipOn(t *testing.T) bool {
	out, err := exec.CommandContext(t.Context(), "csrutil", "status").CombinedOutput()
	text := strings.TrimSpace(string(out))
	t.Log(text)
	switch {
	case err == nil && strings.Contains(text, "status: enabled."):
		return true
	case err == nil && strings.Contains(text, "status: disabled."):
		return false
	}
	t.Fatalf("csrutil status: %v: %s", err, text)
	return false
}

// refusesWithoutSIP checks a Mac without System Integrity Protection: the
// machine has chtc-mac and a pool token, the guard refuses to start and the
// service hears why, and HTCondor does not start.
func refusesWithoutSIP(t *testing.T, stan *fleettest.Person, machine string) {
	t.Helper()
	const why = "this Mac takes no jobs while System Integrity Protection is off"
	var m fleettest.Machine
	fleettest.Eventually(t, "the guard's refusal, as the service hears it", 5*time.Minute, func() (bool, string) {
		stan.Get(machine, &m)
		return m.Failed("guard", why), m.Describe()
	})
	if !strings.HasPrefix(m.Release, "chtc-mac ") || len(m.PoolTokens) == 0 {
		t.Errorf("the machine has %q and %d pool tokens: %s", m.Release, len(m.PoolTokens), m.Describe())
	}
	for _, program := range []string{"condor_master", "condor_startd"} {
		if p := pid(t, program); p != 0 {
			t.Errorf("%s runs (%d) without the guard", program, p)
		}
	}
}

// diagnose shows what the service and the Mac say, for a test that failed.
func diagnose(t *testing.T, f *fleettest.Fleet, stan *fleettest.Person, machine string) {
	t.Log(f.Components(stan, machine))
	for _, c := range []struct {
		title string
		cmd   []string
	}{
		{"System Integrity Protection", []string{"csrutil", "status"}},
		{"htc-zygote status", []string{zygote, "status"}},
		{"the agent's log", []string{"tail", "-n", "60", "/private/var/log/htc-zygote.log"}},
		{"the guard's output", []string{"tail", "-n", "30", componentLogs + "guard.log"}},
		{"start-condor's output", []string{"tail", "-n", "30", componentLogs + "condor.log"}},
		{"MasterLog", []string{"tail", "-n", "40", condorLog + "/MasterLog"}},
		{"StartLog", []string{"tail", "-n", "40", condorLog + "/StartLog"}},
	} {
		out, err := sudoTry(t, time.Minute, c.cmd...)
		if err != nil {
			out += "\n[" + err.Error() + "]"
		}
		t.Logf("--- %s:\n%s", c.title, out)
	}
}

// run runs a command and returns its output, or fails the test.
func run(t *testing.T, limit time.Duration, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the test's own command
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, out, stderr.String())
	}
	return string(out)
}

func sudo(t *testing.T, limit time.Duration, args ...string) {
	t.Helper()
	if out, err := sudoTry(t, limit, args...); err != nil {
		t.Fatalf("sudo %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// sudoTry runs a command as root, without asking for a password.
func sudoTry(t *testing.T, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sudo", append([]string{"-n"}, args...)...).CombinedOutput() //nolint:gosec // the test's own command
	return strings.TrimSpace(string(out)), err
}

// pid is the process of a program, or 0.
func pid(t *testing.T, program string) int {
	out, err := exec.CommandContext(t.Context(), "pgrep", "-x", program).Output() //nolint:gosec // the test's own command
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.Fields(string(out))[0])
	return n
}

// uptime is how long a process has run, from ps's etime, [[dd-]hh:]mm:ss.
func uptime(t *testing.T, pid int) time.Duration {
	out, err := exec.CommandContext(t.Context(), "ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // the test's own command
	if err != nil {
		return 0
	}
	text := strings.TrimSpace(string(out))
	var d time.Duration
	if days, rest, ok := strings.Cut(text, "-"); ok {
		n, _ := strconv.Atoi(days)
		d, text = time.Duration(n)*24*time.Hour, rest
	}
	parts := strings.Split(text, ":")
	for i, unit := range []time.Duration{time.Second, time.Minute, time.Hour} {
		if i < len(parts) {
			n, _ := strconv.Atoi(parts[len(parts)-1-i])
			d += time.Duration(n) * unit
		}
	}
	return d
}
