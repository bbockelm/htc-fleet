//go:build kernel && linux

// The process that keeps the isolation, as htc-zygote starts it, in a network
// namespace of its own. Without cgo, as the program is built, so that it can
// drop its capabilities. Run as root:
//
//	CGO_ENABLED=0 go test -c -tags kernel -o agent.test ./internal/agent
//	sudo ./agent.test -test.v -test.run Kernel

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/nftables"
	"golang.org/x/sys/unix"

	"github.com/bbockelm/htc-fleet/internal/agent/isolatechild"
	"github.com/bbockelm/htc-fleet/internal/isolation"
)

// asChild makes this program the process that keeps the isolation.
const asChild = "HTC_ZYGOTE_TEST_ISOLATE"

func init() {
	beforeTests = func() {
		if os.Getenv(asChild) == "" {
			return
		}
		out := os.Stdout
		os.Stdout = os.Stderr
		if err := RunIsolation(context.Background(), os.Stdin, out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// TestKernelIsolationProcess: the process loads the rules, with CAP_NET_ADMIN
// alone; when it is killed, the rules stay, the report is withdrawn, and a
// new one takes over; when nothing is isolated, the table goes.
func TestKernelIsolationProcess(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, for a network namespace")
	}
	ip, err := exec.LookPath("ip")
	if err != nil {
		t.Skip("needs ip, from iproute2")
	}
	ns := fmt.Sprintf("htczp%d", os.Getpid())
	if out, err := exec.CommandContext(t.Context(), ip, "netns", "add", ns).CombinedOutput(); err != nil { // #nosec G204 -- the test's own
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), ip, "netns", "del", ns).Run() }) // #nosec G204
	fd, err := unix.Open(filepath.Join("/run/netns", ns), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	hasTable := func() bool {
		c, err := nftables.New(nftables.WithNetNSFd(fd))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.ListTableOfFamily(isolation.Table, nftables.TableFamilyINet)
		return err == nil
	}

	t.Setenv(asChild, "1")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "host"), 0o750); err != nil {
		t.Fatal(err)
	}
	g := newIsoGuard(&shared{run: dir, state: dir}, slog.New(slog.NewTextHandler(t.Output(), nil)), func() {})
	var mu sync.Mutex
	var child *isolatechild.Child
	launch := isolatechild.Command(ip, "ip", "netns", "exec", ns, os.Args[0], "-test.run=^$")
	g.sup.Launch = func(ctx context.Context) (*isolatechild.Child, error) {
		c, err := launch(ctx)
		mu.Lock()
		child = c
		mu.Unlock()
		return c, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		g.run(ctx)
	}()
	defer func() {
		cancel()
		<-ran
	}()
	eventually := func(what string, f func() bool) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !f(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				p, _ := g.trouble()
				t.Fatalf("not %s: %s", what, p)
			}
		}
	}

	rel := isolatedSample("1")
	g.set(&isolated{key: "a", releases: []isolatedRelease{{key: "a", rel: rel}}})
	eventually("in effect", func() bool { ok, _ := g.inEffect("a"); return ok })
	if !hasTable() || !fileExists(g.report) || !fileExists(g.marker) {
		t.Fatalf("table %t, report %t, marker %t", hasTable(), fileExists(g.report), fileExists(g.marker))
	}
	mu.Lock()
	first := child
	mu.Unlock()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", first.Pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(status), "\n") {
		if strings.HasPrefix(line, "CapEff:") || strings.HasPrefix(line, "CapPrm:") {
			if f := strings.Fields(line); f[1] != "0000000000001000" {
				t.Errorf("%s: want CAP_NET_ADMIN alone", line)
			}
		}
		if strings.HasPrefix(line, "NoNewPrivs:") && strings.Fields(line)[1] != "1" {
			t.Errorf("%s", line)
		}
	}

	first.Kill()
	eventually("withdrawn", func() bool { ok, _ := g.inEffect("a"); return !ok && !fileExists(g.report) })
	if !hasTable() {
		t.Error("the table went with the process")
	}
	eventually("in effect again", func() bool {
		mu.Lock()
		defer mu.Unlock()
		ok, _ := g.inEffect("a")
		return ok && child != first
	})

	g.set(nil)
	eventually("deleted", func() bool { return !hasTable() && !fileExists(g.marker) })
}
