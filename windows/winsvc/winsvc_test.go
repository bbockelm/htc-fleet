//go:build windows

package winsvc

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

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
