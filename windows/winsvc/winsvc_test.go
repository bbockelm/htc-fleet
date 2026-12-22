//go:build windows

package winsvc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/bbockelm/htc-fleet/windows/service"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// These run on a Windows machine: CI's Windows runner, as an administrator.

func TestReadHost(t *testing.T) {
	h, err := readHost()
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Addresses) == 0 || h.Mode != "nat" {
		t.Errorf("host = %+v", h)
	}
	t.Logf("%s", h.Report().Text())
}

func TestWatchHost(t *testing.T) {
	stop, err := watchHost(func() {})
	if err != nil {
		t.Fatal(err)
	}
	stop()
}

func TestReadMachine(t *testing.T) {
	m := readMachine("ml-dsa-87:x")
	if m.Hostname == "" || !regexp.MustCompile(`^\d+\.\d+$`).MatchString(m.WindowsBuild) {
		t.Errorf("machine = %+v", m)
	}
	t.Logf("%+v", m)
}

func TestLoadMeter(t *testing.T) {
	var m loadMeter
	if l := m.measure(time.Now()); l != -1 {
		t.Errorf("the first measure = %v", l)
	}
	time.Sleep(200 * time.Millisecond) // processor time has to pass
	if l := m.measure(time.Now()); l < 0 {
		t.Errorf("load = %v", l)
	}
}

func TestSessionsAndPower(t *testing.T) {
	if _, err := newTracker().refresh(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := onBattery(); err != nil {
		t.Fatal(err)
	}
	if _, err := totalMemoryMB(); err != nil {
		t.Fatal(err)
	}
	p, err := newPowerRequest("htc-wsl's test")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.hold(true); err != nil {
		t.Fatal(err)
	}
	if err := p.hold(false); err != nil {
		t.Fatal(err)
	}
}

func TestCheckAdminOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "conf")
	if err := mkdirACL(dir, sddlAdmins); err != nil {
		t.Fatal(err)
	}
	if err := CheckAdminOnly(dir, true); err != nil {
		t.Fatalf("a directory only administrators may change: %v", err)
	}
	file := filepath.Join(dir, "50-site.conf")
	if err := os.WriteFile(file, []byte("ZYGOTE_WSL_DISK_GB = 80\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckAdminOnly(file, false); err != nil {
		t.Fatalf("a file an administrator wrote: %v", err)
	}
	s, err := wsl.Load(wsl.Places{Conf: filepath.Join(dir, "none.conf"), Dir: dir, Check: CheckAdminOnly})
	if err != nil || s.DiskGB != 80 {
		t.Fatalf("settings: %+v %v", s, err)
	}

	// Users may write here.
	open := filepath.Join(t.TempDir(), "open")
	if err := mkdirACL(open, sddlAdmins[:len("D:P")]+"(A;OICI;FA;;;BU)"+sddlAdmins[len("D:P"):]); err != nil {
		t.Fatal(err)
	}
	if err := CheckAdminOnly(open, true); err == nil || !strings.Contains(err.Error(), "may change") {
		t.Errorf("a directory that users may change: %v", err)
	}

	// AUTH_SSL_CLIENT_CAFILE: a file of certificates that only
	// administrators may change, and one that users may.
	ca := testCA(t)
	certs := filepath.Join(t.TempDir(), "certs")
	if err := mkdirACL(certs, sddlAdmins); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{certs, open} {
		if err := os.WriteFile(filepath.Join(d, "ca.pem"), ca, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("AUTH_SSL_CLIENT_CAFILE = "+filepath.Join(certs, "ca.pem")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := wsl.Load(wsl.Places{Conf: filepath.Join(dir, "none.conf"), Dir: dir, Check: CheckAdminOnly}); err != nil || string(s.CA) != string(ca) {
		t.Errorf("certificates only administrators may change: %v", err)
	}
	if err := os.WriteFile(file, []byte("AUTH_SSL_CLIENT_CAFILE = "+filepath.Join(open, "ca.pem")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := wsl.Load(wsl.Places{Conf: filepath.Join(dir, "none.conf"), Dir: dir, Check: CheckAdminOnly}); err == nil ||
		!strings.Contains(err.Error(), "may change") {
		t.Errorf("certificates that users may change: %v", err)
	}
}

// testCA is a certificate authority in PEM.
func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestLocalGroups(t *testing.T) {
	token := windows.GetCurrentProcessToken()
	u, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if !administrator(u.User.Sid) {
		t.Errorf("%s, who runs the tests, is not seen as an administrator", account(u.User.Sid))
	}
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	if administrator(users) {
		t.Error("the group of users is an administrator")
	}
}

func TestDPAPI(t *testing.T) {
	sealed, err := protect([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := unprotect(sealed)
	if err != nil || string(plain) != "secret" {
		t.Fatalf("%q %v", plain, err)
	}
}

func TestPasswordACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account")
	if err := writeACL(path, []byte("sealed"), sddlAccountFile); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Errorf("the directory's rights reach the file: %s", sd)
	}
	// What follows the flags, which Windows may add to (AI): the system may
	// do everything, the administrators read, nobody else anything. FA is
	// 0x1f01ff and FR 0x120089.
	want := regexp.MustCompile(`^D:[A-Z]*\(A;;(FA|0x1f01ff);;;SY\)\(A;;(FR|0x120089);;;BA\)$`)
	if got := sd.String(); !want.MatchString(got) {
		t.Errorf("ACL = %s", got)
	}
}

func TestOnlyOneServesThePipe(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\htc-wsl-test-%d`, os.Getpid())
	h, err := makePipe(name, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if h2, err := makePipe(name, true, nil); err == nil {
		_ = windows.CloseHandle(h2)
		t.Fatal("a second first instance was made")
	} else if !strings.Contains(err.Error(), "already serves") {
		t.Errorf("err = %v", err)
	}
}

func TestClientsRefuseAnotherServer(t *testing.T) {
	// A pipe made by this test belongs to its account, not to the system.
	name := fmt.Sprintf(`\\.\pipe\htc-wsl-test-%d-taken`, os.Getpid())
	h, err := makePipe(name, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	go func() { _ = connect(h) }()
	c, err := dialPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(c) }()
	err = checkServer(c)
	if err == nil || !strings.Contains(err.Error(), "not to the system account") {
		t.Errorf("checkServer = %v", err)
	}
}

// A client's command answers while the next request is read.
func TestPipeReadsAndWritesAtOnce(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\htc-wsl-test-%d-both`, os.Getpid())
	h, err := makePipe(name, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan error, 1)
	go func() { connected <- connect(h) }()
	c, err := dialPipe(name)
	if err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}
	client := os.NewFile(uintptr(c), name)
	defer func() { _ = client.Close() }()
	if err := <-connected; err != nil {
		t.Fatal(err)
	}
	server := os.NewFile(uintptr(h), name)
	defer func() { _ = server.Close() }()
	go func() { _, _ = server.Read(make([]byte, 1)) }() // a request that does not come
	done := make(chan error, 1)
	go func() {
		got := make([]byte, 1)
		for i := range 100 {
			if _, err := server.Write([]byte{byte(i)}); err != nil {
				done <- err
				return
			}
			if _, err := client.Read(got); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the replies waited for the read")
	}
}

func TestProcessIdentity(t *testing.T) {
	user, image, err := processIdentity(uint32(os.Getpid())) //nolint:gosec // a process ID
	if err != nil {
		t.Fatal(err)
	}
	if user.IsWellKnown(windows.WinLocalSystemSid) {
		t.Error("the tests run as the system account")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(image, exe) {
		t.Errorf("image = %q, want %q", image, exe)
	}
}

func TestProgramOf(t *testing.T) {
	for command, want := range map[string]string{
		`"C:\Program Files\htc-fleet\htc-wsl.exe" service`: `C:\Program Files\htc-fleet\htc-wsl.exe`,
		`C:\Program Files\htc-fleet\htc-wsl.exe service`:   `C:\Program Files\htc-fleet\htc-wsl.exe`,
		`C:\htc\htc-wsl.EXE`:                               `C:\htc\htc-wsl.EXE`,
		`"C:\htc\htc-wsl.exe"`:                             `C:\htc\htc-wsl.exe`,
	} {
		if got := programOf(command); got != want {
			t.Errorf("programOf(%q) = %q, want %q", command, got, want)
		}
	}
	if !samePath(`C:\Program Files\X.exe`, `c:\program files\x.exe`) || samePath(`C:\a.exe`, `C:\b.exe`) {
		t.Error("samePath")
	}
}

// runAs with this process's own token: output, exit status, environment, a
// program left behind, a cancelled context.
func TestRunAs(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &token); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = token.Close() }()
	if w := (&Session{Token: token}).where(); !strings.Contains(w, "window station") {
		t.Errorf("where: %s", w)
	} else {
		t.Log(w)
	}
	cmd := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	dir := t.TempDir()
	env := append(os.Environ(), "HTC_RUNAS=here")
	out, err := runAs(t.Context(), token, dir, env, []string{cmd, "/c", "echo %HTC_RUNAS% & cd & exit 3"})
	if err == nil || err.Error() != "exit status 3" {
		t.Errorf("err = %v", err)
	}
	if text := string(out); !strings.Contains(text, "here") || !strings.Contains(strings.ToLower(text), strings.ToLower(dir)) {
		t.Errorf("out = %q", text)
	}
	if out, err := runAs(t.Context(), token, dir, env, []string{cmd, "/c", "echo ok"}); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Errorf("out = %q, err = %v", out, err)
	}
	// A program left behind keeps the output open for a minute. It runs
	// elsewhere, so that the directory can be removed.
	began := time.Now()
	if out, err := runAs(t.Context(), token, dir, env, []string{cmd, "/c", "start /b /d %SystemRoot% ping -n 60 127.0.0.1 & echo left"}); err != nil || !strings.Contains(string(out), "left") {
		t.Errorf("out = %q, err = %v", out, err)
	}
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("runAs waited %v for the program left behind", took)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := runAs(ctx, token, dir, env, []string{cmd, "/c", "ping -n 600 127.0.0.1"})
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled program ended well")
		}
	case <-time.After(time.Minute):
		t.Fatal("a cancelled program went on")
	}
}

// testPipeName is a pipe of this test process.
func testPipeName(t *testing.T) string {
	t.Helper()
	name, err := newPipeName()
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// The service knows a client by the token that the client gave the pipe.
func TestIdentifyFromToken(t *testing.T) {
	name := testPipeName(t)
	h, err := makePipe(name, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := os.NewFile(uintptr(h), name)
	defer func() { _ = server.Close() }()
	connected := make(chan error, 1)
	go func() { connected <- connect(h) }()
	c, err := dialPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	client := os.NewFile(uintptr(c), name)
	defer func() { _ = client.Close() }()
	if err := <-connected; err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	got, err := identify(h)
	if err != nil {
		t.Fatal(err)
	}

	var primary windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &primary); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = primary.Close() }()
	var own windows.Token
	if err := windows.DuplicateTokenEx(primary, windows.TOKEN_QUERY, nil, windows.SecurityIdentification, windows.TokenImpersonation, &own); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = own.Close() }()
	want, err := clientOf(own)
	if err != nil {
		t.Fatal(err)
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		t.Fatal(err)
	}
	if got != want || got.Session != session || got.System || got.User == "" {
		t.Errorf("client = %+v, want %+v in session %d", got, want, session)
	}
	t.Logf("client = %+v", got)
}

// A name that another process took is skipped.
func TestPipeNameTaken(t *testing.T) {
	taken, free := testPipeName(t), testPipeName(t)
	h, err := makePipe(taken, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	names := []string{taken, free}
	next := func() (string, error) {
		n := names[0]
		names = names[1:]
		return n, nil
	}
	h2, name, err := firstPipe(next, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = windows.CloseHandle(h2)
	if name != free {
		t.Errorf("name = %s, want %s", name, free)
	}
	always := func() (string, error) { return taken, nil }
	if _, _, err := firstPipe(always, nil); err == nil || !errors.Is(err, errPipeTaken) {
		t.Errorf("firstPipe with every name taken = %v", err)
	}
}

func TestValidPipeName(t *testing.T) {
	name := testPipeName(t)
	if !validPipeName(name) {
		t.Errorf("%s", name)
	}
	for _, bad := range []string{`\\.\pipe\htc-wsl`, `\\.\pipe\htc-wsl-xyz`, `\\.\pipe\fleet-` + strings.Repeat("a", 32),
		strings.ToUpper(name), name + "0", `\\server\pipe\htc-wsl-` + strings.Repeat("a", 32)} {
		if validPipeName(bad) {
			t.Errorf("%s is valid", bad)
		}
	}
}

// The service names its pipe in the registry while it serves it, and a
// client finds it there; a squatter on the old name changes nothing.
func TestServePipeNamesItself(t *testing.T) {
	old, err := windows.UTF16PtrFromString(`\\.\pipe\htc-wsl`)
	if err != nil {
		t.Fatal(err)
	}
	if h, err := windows.CreateNamedPipe(old, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_TYPE_BYTE, 1, 512, 512, 0, nil); err == nil {
		defer func() { _ = windows.CloseHandle(h) }()
	}
	key := fmt.Sprintf(`SOFTWARE\HTC Fleet test %d\Service`, os.Getpid())
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, key)
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, filepath.Dir(key))
	})
	s := service.New(nil, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- servePipe(ctx, s, t.Logf, pipePlaces{key: key, newName: newPipeName}) }()
	var name string
	deadline := time.Now().Add(10 * time.Second)
	for {
		name, err = servicePipe(key)
		if err == nil {
			break
		}
		select {
		case err := <-served:
			if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Skipf("HKEY_LOCAL_MACHINE is not this test's to change: %v", err)
			}
			t.Fatalf("servePipe: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pipe was not named: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	h, err := dialPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), name)
	if err := wsl.NewReport(service.KindControl).Set("Command", "status").Encode(f); err != nil {
		t.Fatal(err)
	}
	dec := wsl.NewDecoder(f)
	var lines []string
	for {
		r, err := dec.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if l, ok := r.Get("Line"); ok {
			lines = append(lines, l)
		}
		if _, ok := r.Get("Exit"); ok {
			break
		}
	}
	_ = f.Close()
	if !slices.Contains(lines, "Distribution: not running") {
		t.Errorf("status: %q", lines)
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if _, err := servicePipe(key); !errors.Is(err, errNotRunning) {
		t.Errorf("after the service: %v", err)
	}
}
