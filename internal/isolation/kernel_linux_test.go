//go:build kernel && linux

// The rules in the kernel: a host in a network namespace, with the bridges of
// the jobs and the execution point, a LAN and a router behind it, as
// spark/tests/firewall.sh builds them for the guard. Run as root:
//
//	go test -c -tags kernel -o isolation.test ./internal/isolation
//	sudo ./isolation.test -test.v

package isolation

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// world is the namespaces, by role, and their file descriptors.
type world struct {
	t      *testing.T // where failures go
	root   *testing.T // what cleans up
	prefix string
	fds    map[string]int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root, for network namespaces")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("needs ip, from iproute2")
	}
	return &world{t: t, root: t, prefix: fmt.Sprintf("htcz%d-", os.Getpid()), fds: map[string]int{}}
}

// run runs ip.
func (w *world) run(args ...string) {
	w.t.Helper()
	if out, err := exec.CommandContext(context.Background(), "ip", args...).CombinedOutput(); err != nil { // #nosec G204 -- the test's own commands
		w.t.Fatalf("ip %v: %v\n%s", args, err, out)
	}
}

// ns makes a namespace with lo up.
func (w *world) ns(role string) {
	w.t.Helper()
	name := w.prefix + role
	w.run("netns", "add", name)
	w.root.Cleanup(func() { _ = exec.CommandContext(context.Background(), "ip", "netns", "del", name).Run() }) // #nosec G204
	fd, err := unix.Open(filepath.Join("/run/netns", name), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		w.t.Fatal(err)
	}
	w.root.Cleanup(func() { _ = unix.Close(fd) })
	w.fds[role] = fd
	w.ip(role, "link", "set", "lo", "up")
	// Interfaces made from here on use their IPv6 addresses at once.
	w.run("netns", "exec", name, "sysctl", "-q", "-w", "net.ipv6.conf.default.accept_dad=0", "net.ipv6.conf.all.accept_dad=0")
	// A namespace's IPv4 settings start as the machine's. Loose reverse-path
	// filtering everywhere, as Ubuntu sets it, so that the test does not
	// depend on the machine it runs on.
	w.run("netns", "exec", name, "sysctl", "-q", "-w", "net.ipv4.conf.all.rp_filter=2", "net.ipv4.conf.default.rp_filter=2")
}

func (w *world) ip(role string, args ...string) {
	w.t.Helper()
	w.run(append([]string{"-n", w.prefix + role}, args...)...)
}

// bridge makes a bridge on the host with an address.
func (w *world) bridge(name, addr string) {
	w.t.Helper()
	w.ip("host", "link", "add", name, "type", "bridge")
	w.ip("host", "addr", "add", addr, "dev", name)
	w.ip("host", "link", "set", name, "up")
}

// attach makes a namespace with an address on one of the host's bridges.
func (w *world) attach(role, bridge, addr, gateway string) {
	w.t.Helper()
	w.ns(role)
	w.ip("host", "link", "add", "v"+role, "type", "veth", "peer", "name", "eth0", "netns", w.prefix+role)
	w.ip("host", "link", "set", "v"+role, "master", bridge, "up")
	w.ip(role, "addr", "add", addr, "dev", "eth0")
	w.ip(role, "link", "set", "eth0", "up")
	if gateway != "" {
		w.ip(role, "route", "add", "default", "via", gateway)
	}
}

// in runs f with its thread in a namespace; sockets it makes stay there.
func in(fd int, f func() error) error {
	runtime.LockOSThread()
	self, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		runtime.UnlockOSThread()
		return err
	}
	defer func() { _ = unix.Close(self) }()
	if err := unix.Setns(fd, unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		return err
	}
	ferr := f()
	if err := unix.Setns(self, unix.CLONE_NEWNET); err == nil {
		runtime.UnlockOSThread() // otherwise the thread ends with the goroutine
	}
	return ferr
}

// listen accepts TCP connections on a port, on every address of a namespace,
// IPv4 and IPv6.
func (w *world) listen(role string, ports ...int) {
	w.t.Helper()
	for _, port := range ports {
		var l net.Listener
		err := in(w.fds[role], func() (err error) {
			l, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
			return err
		})
		if err != nil {
			w.t.Fatalf("%s: %v", role, err)
		}
		w.root.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
	}
}

// reaches is whether a TCP connection from a namespace opens in a second.
func (w *world) reaches(role, addr string, port int) bool {
	var c net.Conn
	err := in(w.fds[role], func() (err error) {
		d := net.Dialer{Timeout: time.Second}
		c, err = d.DialContext(context.Background(), "tcp", net.JoinHostPort(addr, fmt.Sprint(port)))
		return err
	})
	if err == nil {
		_ = c.Close()
	}
	return err == nil
}

func (w *world) try(what string, want bool, role, addr string, port int) {
	w.t.Helper()
	if got := w.reaches(role, addr, port); got != want {
		w.t.Errorf("%s (%s to %s:%d): got %t, want %t", what, role, addr, port, got, want)
	}
}

// forgetNeighbours empties the neighbour tables of the job and of the host's
// side of its bridge.
func (w *world) forgetNeighbours() {
	w.t.Helper()
	w.ip("job", "neigh", "flush", "dev", "eth0")
	w.ip("host", "neigh", "flush", "dev", "chtc-jobs0")
}

// dial opens a TCP connection from a namespace.
func (w *world) dial(role, addr string, port int) net.Conn {
	w.t.Helper()
	var c net.Conn
	err := in(w.fds[role], func() (err error) {
		d := net.Dialer{Timeout: time.Second}
		c, err = d.DialContext(context.Background(), "tcp", net.JoinHostPort(addr, fmt.Sprint(port)))
		return err
	})
	if err != nil {
		w.t.Fatalf("%s to %s:%d: %v", role, addr, port, err)
	}
	return c
}

// echo answers what each connection to a port sends.
func (w *world) echo(role string, port int) {
	w.t.Helper()
	var l net.Listener
	err := in(w.fds[role], func() (err error) {
		l, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
		return err
	})
	if err != nil {
		w.t.Fatalf("%s: %v", role, err)
	}
	w.root.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

// echoes is whether a byte sent on a connection comes back in a second.
func echoes(c net.Conn) bool {
	_ = c.SetDeadline(time.Now().Add(time.Second))
	if _, err := c.Write([]byte{'x'}); err != nil {
		return false
	}
	b := make([]byte, 1)
	_, err := io.ReadFull(c, b)
	return err == nil
}

// udpListen receives UDP datagrams on a port in a namespace; group, if set,
// is a multicast group joined on eth0.
func (w *world) udpListen(role string, port int, group string) *net.UDPConn {
	w.t.Helper()
	var c *net.UDPConn
	err := in(w.fds[role], func() error {
		if group == "" {
			l, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", fmt.Sprintf(":%d", port))
			if err == nil {
				c = l.(*net.UDPConn)
			}
			return err
		}
		ifi, err := net.InterfaceByName("eth0")
		if err != nil {
			return err
		}
		c, err = net.ListenMulticastUDP("udp4", ifi, &net.UDPAddr{IP: net.ParseIP(group), Port: port})
		return err
	})
	if err != nil {
		w.t.Fatalf("%s: %v", role, err)
	}
	w.root.Cleanup(func() { _ = c.Close() })
	return c
}

// heard sends a datagram from a namespace and says whether the listener got
// it in a second.
func (w *world) heard(l *net.UDPConn, role, addr string, port int) bool {
	w.t.Helper()
	msg := fmt.Sprintf("%s-%d", role, time.Now().UnixNano())
	err := in(w.fds[role], func() error {
		c, err := (&net.Dialer{}).DialContext(context.Background(), "udp4", net.JoinHostPort(addr, fmt.Sprint(port)))
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		raw, err := c.(*net.UDPConn).SyscallConn()
		if err != nil {
			return err
		}
		var serr error
		if err := raw.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_TTL, 8)
		}); err != nil {
			return err
		}
		if serr != nil {
			return serr
		}
		_, err = c.Write([]byte(msg))
		return err
	})
	if err != nil {
		w.t.Fatalf("sending from %s: %v", role, err)
	}
	b := make([]byte, 100)
	for {
		_ = l.SetReadDeadline(time.Now().Add(time.Second))
		n, err := l.Read(b)
		if err != nil {
			return false
		}
		if string(b[:n]) == msg {
			return true
		}
	}
}

// mroute makes the host a multicast router for a group, from each source on
// its interface to the LAN, as a multicast routing daemon would.
func (w *world) mroute(group string, sources map[string]string) {
	w.t.Helper()
	const mrtInit, mrtAddVif, mrtAddMFC, viffUseIfindex = 200, 202, 204, 0x8
	var fd int
	err := in(w.fds["host"], func() error {
		var err error
		if fd, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_IGMP); err != nil {
			return err
		}
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, mrtInit, 1); err != nil {
			return fmt.Errorf("MRT_INIT: %w", err)
		}
		vifs := map[string]uint16{}
		for _, name := range append([]string{"lan0"}, slices.Sorted(maps.Keys(sources))...) {
			ifi, err := net.InterfaceByName(name)
			if err != nil {
				return err
			}
			vifs[name] = uint16(len(vifs)) // #nosec G115 -- a few
			vif := make([]byte, 16)        // struct vifctl
			binary.NativeEndian.PutUint16(vif[0:], vifs[name])
			vif[2], vif[3] = viffUseIfindex, 1                        // flags, threshold
			binary.NativeEndian.PutUint32(vif[8:], uint32(ifi.Index)) // #nosec G115
			if err := unix.SetsockoptString(fd, unix.IPPROTO_IP, mrtAddVif, string(vif)); err != nil {
				return fmt.Errorf("MRT_ADD_VIF %s: %w", name, err)
			}
		}
		for dev, src := range sources {
			mfc := make([]byte, 60) // struct mfcctl
			copy(mfc[0:], netip.MustParseAddr(src).AsSlice())
			copy(mfc[4:], netip.MustParseAddr(group).AsSlice())
			binary.NativeEndian.PutUint16(mfc[8:], vifs[dev])
			mfc[10+vifs["lan0"]] = 1 // out to the LAN
			if err := unix.SetsockoptString(fd, unix.IPPROTO_IP, mrtAddMFC, string(mfc)); err != nil {
				return fmt.Errorf("MRT_ADD_MFC %s: %w", src, err)
			}
		}
		return nil
	})
	if err != nil {
		w.t.Fatal(err)
	}
	w.root.Cleanup(func() { _ = unix.Close(fd) })
}

// build makes the host and its neighbours.
func (w *world) build() {
	w.ns("host")
	w.run("netns", "exec", w.prefix+"host", "sysctl", "-q", "-w", "net.ipv4.ip_forward=1")
	// The jobs' and the execution point's bridges, as Docker makes them, and
	// an earlier release's execution point that is still draining.
	w.bridge("chtc-jobs0", "172.30.0.1/24")
	w.attach("job", "chtc-jobs0", "172.30.0.2/24", "172.30.0.1")
	w.bridge("htc-ep0", "172.31.0.1/24")
	w.attach("ep", "htc-ep0", "172.31.0.2/24", "172.31.0.1")
	w.bridge("chtc-ep0", "172.29.0.1/24")
	w.attach("oldep", "chtc-ep0", "172.29.0.2/24", "172.29.0.1")
	// The host's network uses public addresses. Its router leads to "the
	// internet", 192.0.2.80, and to a private network further away. Replies
	// to the bridges go back through the host, which Docker would masquerade.
	w.bridge("lan0", "203.0.113.1/24")
	w.attach("lan", "lan0", "203.0.113.50/24", "")
	w.attach("router", "lan0", "203.0.113.254/24", "")
	w.ip("router", "addr", "add", "192.0.2.80/32", "dev", "lo")
	w.ip("router", "addr", "add", "10.1.2.3/32", "dev", "lo")
	for _, role := range []string{"lan", "router"} {
		w.ip(role, "route", "add", "172.16.0.0/12", "via", "203.0.113.1")
	}
	w.ip("host", "route", "add", "default", "via", "203.0.113.254")
	// IPv6: unique local addresses on the bridges, masqueraded, as Docker
	// gives them, and a public LAN. The router's link-local address is the
	// default gateway, as for a router that advertises itself, and its public
	// one is the gateway to 2001:db8:ee::/48. Behind it are "the internet",
	// 2001:db8:ff::80 and 2001:db8:ee::80, a unique local network further
	// away, and addresses in the ranges that embed IPv4 ones and in
	// site-local.
	w.run("netns", "exec", w.prefix+"host", "sysctl", "-q", "-w", "net.ipv6.conf.all.forwarding=1")
	for _, x := range []struct{ role, bridge, net string }{
		{"job", "chtc-jobs0", "fd00:30::"}, {"ep", "htc-ep0", "fd00:31::"}, {"oldep", "chtc-ep0", "fd00:29::"},
	} {
		w.ip("host", "addr", "add", x.net+"1/64", "dev", x.bridge, "nodad")
		w.ip(x.role, "addr", "add", x.net+"2/64", "dev", "eth0", "nodad")
		w.ip(x.role, "-6", "route", "add", "default", "via", x.net+"1")
	}
	w.ip("host", "addr", "add", "2001:db8:1::1/64", "dev", "lan0", "nodad")
	w.ip("lan", "addr", "add", "2001:db8:1::50/64", "dev", "eth0", "nodad")
	w.ip("lan", "-6", "route", "add", "fd00::/8", "via", "2001:db8:1::1")
	w.ip("router", "addr", "add", "2001:db8:1::fe/64", "dev", "eth0", "nodad")
	w.ip("router", "addr", "add", "fe80::1/64", "dev", "eth0", "nodad")
	for _, a := range append([]string{"2001:db8:ff::80/128", "2001:db8:ee::80/128", "fd99::3/128"}, embedded...) {
		w.ip("router", "addr", "add", a, "dev", "lo")
	}
	w.ip("host", "-6", "route", "add", "default", "via", "fe80::1", "dev", "lan0")
	w.ip("host", "-6", "route", "add", "2001:db8:ee::/48", "via", "2001:db8:1::fe")
	masquerade(w.t, w.fds["host"])
	for _, role := range []string{"lan", "router", "job", "ep", "oldep"} {
		w.listen(role, 25, 53, 80, 9618)
	}
	w.echo("router", 7)
	w.listen("host", 53, 80)
}

// embedded are addresses in the fixed IPv6 ranges that a gateway may lead
// to: IPv4-compatible, translated, NAT64, 6to4 and Teredo forms of
// 10.1.2.3, and a site-local one.
var embedded = []string{"::a01:203/128", "::ffff:0:a01:203/128", "64:ff9b::a01:203/128", "64:ff9b:1::a01:203/128", "2002:a01:203::1/128", "2001::a01:203/128", "fec0::3/128"}

// config is what the test changes between loads.
type config struct {
	mu        sync.Mutex
	pool      []netip.Addr
	host      []netip.Addr // another host the execution point reaches, on 80/tcp
	open      []netip.Prefix
	allow     []netip.Prefix
	block     []netip.Prefix
	resolvers string // a resolv.conf
}

func (c *config) spec(netns int, dir string) (*Spec, error) {
	n, err := ReadNetwork(netns)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	conf := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(conf, []byte(c.resolvers), 0o600); err != nil {
		return nil, err
	}
	allow := func() []Reach {
		if len(c.allow) == 0 {
			return nil
		}
		return []Reach{{Nets: c.allow}}
	}
	return &Spec{
		Zones: []Zone{
			{Name: "ep", Bridges: []string{"htc-ep0", "chtc-ep0"}, Reach: append([]Reach{
				{Resolvers: true},
				{Host: "pool.example", Addrs: c.pool, Ports: []Port{PoolPort}, Pool: true},
				{Host: "printer.example", Addrs: c.host, Ports: []Port{{"tcp", 80}}},
			}, allow()...)},
			{Name: "jobs", Bridges: []string{"chtc-jobs0"}, Reach: append([]Reach{{Resolvers: true}}, allow()...)},
		},
		BlockNets:  c.block,
		BlockPorts: []Port{{"tcp", 25}},
		OpenNets:   c.open,
		Resolvers:  ReadResolvers(conf),
		Network:    n,
		Supersede:  []string{"inet chtc_spark", "inet htc_ep"},
	}, nil
}

func (c *config) set(f func(*config)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

// keeper runs a Keeper and gives its reports.
type keeper struct {
	k       *Keeper
	reports chan Status
	fails   chan error
	stop    context.CancelFunc
	done    chan error
	closed  bool
}

func startKeeper(t *testing.T, netns int, c *config) *keeper {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	dir := t.TempDir()
	kp := &keeper{reports: make(chan Status, 1000), fails: make(chan error, 1000), stop: stop, done: make(chan error, 1)}
	kp.k = NewKeeper(&NFTables{NetNS: netns}, func(context.Context) (*Spec, error) { return c.spec(netns, dir) })
	kp.k.Watch = Follow(netns)
	kp.k.Every = time.Minute // only news makes a pass here
	kp.k.Report = func(s Status) { kp.reports <- s }
	kp.k.Fail = func(err error) { kp.fails <- err }
	go func() { kp.done <- kp.k.Run(ctx) }()
	return kp
}

func (kp *keeper) close(t *testing.T) {
	t.Helper()
	if kp.closed {
		return
	}
	kp.closed = true
	kp.stop()
	if err := <-kp.done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}
}

// loaded waits for a report of rules loaded that satisfy ok.
func (kp *keeper) loaded(t *testing.T, what string, ok func(Status) bool) Status {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case s := <-kp.reports:
			if s.Loaded && ok(s) {
				return s
			}
		case err := <-kp.fails:
			t.Fatalf("%s: %v", what, err)
		case <-deadline:
			t.Fatalf("%s: no load in 10 s", what)
		}
	}
}

// anyStatus is every report.
func anyStatus(Status) bool { return true }

func TestKernel(t *testing.T) {
	w := newWorld(t)
	w.build()
	host := w.fds["host"]
	cfg := &config{pool: []netip.Addr{netip.MustParseAddr("192.0.2.80")}}

	t.Run("without the rules", func(t *testing.T) {
		w.t = t
		for _, from := range []string{"job", "ep", "oldep"} {
			w.try("to the host", true, from, "172.30.0.1", 80)
			w.try("to the host's LAN", true, from, "203.0.113.50", 80)
		}
		w.try("job to the internet", true, "job", "192.0.2.80", 80)
		w.try("job to the execution point", true, "job", "172.31.0.2", 9618)
		// What the rules refuse over IPv6 is otherwise reachable.
		for _, from := range []string{"job", "ep", "oldep"} {
			w.try("to the internet over IPv6", true, from, "2001:db8:ff::80", 80)
		}
		for _, to := range []string{"2001:db8:ee::80", "2001:db8:1::50", "2001:db8:1::fe", "fd99::3", "fd00:31::2"} {
			w.try("job over IPv6", true, "job", to, 80)
		}
		for _, p := range embedded {
			w.try("job over IPv6", true, "job", netip.MustParsePrefix(p).Addr().String(), 80)
		}
		w.try("LAN to the job over IPv6", true, "lan", "fd00:30::2", 80)
	})

	// An earlier release's table, which a load deletes
	c, err := nftables.New(nftables.WithNetNSFd(host))
	if err != nil {
		t.Fatal(err)
	}
	c.AddTable(&nftables.Table{Name: "chtc_spark", Family: nftables.TableFamilyINet})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	dnat(t, host)

	t.Run("without the rule for published ports", func(t *testing.T) {
		w.t = t
		spec, err := cfg.spec(host, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r, err := Compile(spec)
		if err != nil {
			t.Fatal(err)
		}
		r.Chains[0].Rules = slices.DeleteFunc(r.Chains[0].Rules, func(x Rule) bool { return x.CtDNAT })
		if err := (&NFTables{NetNS: host}).Load(r); err != nil {
			t.Fatal(err)
		}
		w.try("job to a port the host publishes", true, "job", "203.0.113.1", 8080)
		tables, err := c.ListTablesOfFamily(nftables.TableFamilyINet)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(tables, func(x *nftables.Table) bool { return x.Name == "chtc_spark" }) {
			t.Error("the earlier release's table is still there")
		}
		// The keeper starts from no table, so that what it loads, and not
		// what this left, is what "ports the host publishes" tests.
		if err := (&NFTables{NetNS: host}).Remove(nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("without each of the rules for IPv6", func(t *testing.T) {
		w.t = t
		withoutIPv6Rules(t, w, host)
	})

	var kp *keeper
	t.Cleanup(func() {
		if kp != nil {
			kp.close(t)
		}
	})
	kp = startKeeper(t, host, cfg)
	first := kp.loaded(t, "the first load", anyStatus)

	t.Run("with them", func(t *testing.T) {
		w.t = t
		withThem(t, w, first)
	})

	t.Run("ports the host publishes", func(t *testing.T) {
		w.t = t
		w.try("job to a port the host publishes", false, "job", "203.0.113.1", 8080)
		w.try("job to where that port leads", true, "job", "192.0.2.80", 80)
	})

	t.Run("untracked into a bridge", func(t *testing.T) {
		w.t = t
		untracked(t, w)
	})

	// The keeper stops, as when the zygote is held up; the rules stay.
	kp.close(t)
	t.Run("a network, an address and a router while nothing follows", func(t *testing.T) {
		w.t = t
		whileNothingFollows(w)
	})

	kp = startKeeper(t, host, cfg)
	t.Run("the router once it is seen", func(t *testing.T) {
		w.t = t
		routersSeen(t, w, kp)
	})

	t.Run("without an IPv6 gateway", func(t *testing.T) {
		w.t = t
		withoutIPv6Gateway(t, w, kp)
	})

	t.Run("rules that something else changes", func(t *testing.T) {
		w.t = t
		tamper(t, w, c, kp, host)
	})

	// reload changes the configuration and waits for a report of the rules
	// that it and the network make now, past any report of earlier rules.
	dir := t.TempDir()
	reload := func(t *testing.T, what string, f func(*config)) {
		t.Helper()
		cfg.set(f)
		kp.k.Poke()
		kp.loaded(t, what, func(s Status) bool {
			spec, err := cfg.spec(host, dir)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			r, err := Compile(spec)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			return s.Rules != nil && Text(s.Rules) == Text(r)
		})
	}
	t.Run("another host on the LAN", func(t *testing.T) {
		w.t = t
		// With an address outside too, so that the rules change and load.
		reload(t, "a host on the LAN, not open", func(c *config) {
			c.host = []netip.Addr{netip.MustParseAddr("203.0.113.50"), netip.MustParseAddr("192.0.2.80"),
				netip.MustParseAddr("2001:db8:1::50"), netip.MustParseAddr("2001:db8:ff::80")}
		})
		w.try("execution point to the host, which is not open", false, "ep", "203.0.113.50", 80)
		w.try("execution point to the host over IPv6, which is not open", false, "ep", "2001:db8:1::50", 80)
		reload(t, "a host on the LAN, open", func(c *config) {
			c.open = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8:1::/64")}
		})
		w.try("execution point to the host, open", true, "ep", "203.0.113.50", 80)
		w.try("execution point to the host's other ports", false, "ep", "203.0.113.50", 9618)
		w.try("execution point to the host over IPv6, open", true, "ep", "2001:db8:1::50", 80)
		w.try("execution point to the host's other ports over IPv6", false, "ep", "2001:db8:1::50", 9618)
		reload(t, "no host", func(c *config) { c.host, c.open = nil, nil })
	})
	t.Run("the pool on the LAN", func(t *testing.T) {
		w.t = t
		// As spark/tests/firewall.sh: the pool's port, and nothing else, from
		// the execution point only, though the LAN is refused and not open.
		reload(t, "the pool on the LAN", func(c *config) {
			c.pool = []netip.Addr{netip.MustParseAddr("203.0.113.50"), netip.MustParseAddr("2001:db8:1::50")}
		})
		for _, a := range []string{"203.0.113.50", "2001:db8:1::50"} {
			w.try("execution point to the pool", true, "ep", a, 9618)
			w.try("earlier execution point to the pool", true, "oldep", a, 9618)
			w.try("execution point to the pool's other ports", false, "ep", a, 80)
			w.try("job to the pool", false, "job", a, 9618)
		}
	})
	t.Run("a VPN's tunnel", func(t *testing.T) {
		w.t = t
		vpnTunnel(t, w, kp, reload)
	})
	t.Run("name servers", func(t *testing.T) {
		w.t = t
		reload(t, "the LAN's name server", func(c *config) {
			c.resolvers = "nameserver 203.0.113.50\nnameserver 127.0.0.53\nnameserver 2001:db8:1::50\nnameserver fe80::1%lan0\nnameserver ::1\n"
		})
		for _, a := range []string{"203.0.113.50", "2001:db8:1::50"} {
			w.try("job to the name server, DNS", true, "job", a, 53)
			w.try("job to the name server, anything else", false, "job", a, 80)
		}
		reload(t, "a name server on the host", func(c *config) { c.resolvers = "nameserver 203.0.113.1\nnameserver 2001:db8:1::1\n" })
		for _, a := range []string{"203.0.113.1", "2001:db8:1::1"} {
			w.try("job to the host's name server, DNS", false, "job", a, 53)
			w.try("job to the host's name server, anything else", false, "job", a, 80)
		}
	})
	t.Run("allowed and blocked networks", func(t *testing.T) {
		w.t = t
		// A connection open before the address is blocked stays open, as
		// from_zone accepts what is established first.
		c := w.dial("job", "192.0.2.80", 7)
		defer func() { _ = c.Close() }()
		if !echoes(c) {
			t.Fatal("the connection to the echo port does not work")
		}
		reload(t, "allow and block", func(c *config) {
			c.allow = []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24"), netip.MustParsePrefix("fd99::/64")}
			c.block = []netip.Prefix{netip.MustParsePrefix("192.0.2.80/32"), netip.MustParsePrefix("2001:db8:ff::80/128")}
		})
		w.try("job to an allowed private network", true, "job", "10.1.2.3", 80)
		w.try("job to a blocked address", false, "job", "192.0.2.80", 80)
		w.try("job to an allowed unique local network", true, "job", "fd99::3", 80)
		w.try("job to a blocked IPv6 address", false, "job", "2001:db8:ff::80", 80)
		w.try("job to the internet over IPv6 elsewhere", true, "job", "2001:db8:ee::80", 80)
		if !echoes(c) {
			t.Error("a connection open before its address was blocked was cut")
		}
	})

	t.Run("a gateway on a zone's bridge", func(t *testing.T) {
		w.t = t
		bridgeGateways(t, w, cfg, kp)
	})

	t.Run("broadcast and multicast", func(t *testing.T) {
		w.t = t
		broadcastAndMulticast(t, w, reload)
	})

	t.Run("the same as nft makes from the text", func(t *testing.T) {
		w.t = t
		sameAsNFT(t, w, host)
	})

	kp.close(t)
	kp = startKeeper(t, host, cfg)
	t.Run("a later run keeps the rules it finds", func(t *testing.T) {
		select {
		case s := <-kp.reports:
			if s.Loaded {
				t.Error("the rules were loaded again")
			}
		case err := <-kp.fails:
			t.Fatal(err)
		case <-time.After(10 * time.Second):
			t.Fatal("no report in 10 s")
		}
	})
}

// vpnTunnel: the host's own split-tunnel VPN, a point-to-point tunnel to the
// router whose far end has a public address, with routes through it, without
// a gateway, to a public network, a private one and a reserved range, and one
// to another public network through the far end. None of them is reached,
// as none of the host's networks is, but the pool is reached in the private
// network, and another host, such as the broker, at a public address or in
// an open network.
func vpnTunnel(t *testing.T, w *world, kp *keeper, reload func(*testing.T, string, func(*config))) {
	for _, x := range []struct{ role, local, remote, addr, peer string }{
		{"host", "203.0.113.1", "203.0.113.254", "10.99.0.1", "128.105.82.1"},
		{"router", "203.0.113.254", "203.0.113.1", "128.105.82.1", "10.99.0.1"},
	} {
		w.ip(x.role, "link", "add", "vpn0", "type", "ipip", "local", x.local, "remote", x.remote)
		w.ip(x.role, "addr", "add", x.addr, "peer", x.peer, "dev", "vpn0")
		w.ip(x.role, "link", "set", "vpn0", "up")
	}
	defer func() {
		for _, role := range []string{"host", "router"} {
			w.ip(role, "link", "del", "vpn0")
		}
		kp.loaded(t, "the tunnel gone", func(s Status) bool { return !slices.Contains(s.Rules.PointToPoint, "vpn0") })
	}()
	for _, a := range []string{"128.105.82.217/32", "128.104.9.9/32", "10.88.0.5/32", "10.88.0.6/32", "198.18.82.217/32", "240.0.0.9/32"} {
		w.ip("router", "addr", "add", a, "dev", "lo")
	}
	for _, r := range [][]string{{"128.105.82.0/23", "dev", "vpn0"}, {"10.88.0.0/16", "dev", "vpn0"}, {"198.18.0.0/15", "dev", "vpn0"},
		{"240.0.0.0/4", "dev", "vpn0"}, {"128.104.9.0/24", "via", "128.105.82.1", "dev", "vpn0"}} {
		w.ip("host", append([]string{"route", "add"}, r...)...)
	}
	kp.loaded(t, "the tunnel", func(s Status) bool {
		return slices.Contains(s.Rules.PointToPoint, "vpn0") && slices.Contains(s.Rules.Blocked, netip.MustParsePrefix("128.104.9.0/24"))
	})
	for _, from := range []string{"job", "ep"} {
		w.try(from+" to a public network through the tunnel", false, from, "128.105.82.217", 80)
		w.try(from+" to a public network through the tunnel's far end", false, from, "128.104.9.9", 80)
		w.try(from+" to the tunnel's far end itself", false, from, "128.105.82.1", 80)
		w.try(from+" to a private network through the tunnel", false, from, "10.88.0.5", 80)
		w.try(from+" to the benchmarking range through the tunnel", false, from, "198.18.82.217", 80)
		w.try(from+" to the reserved range through the tunnel", false, from, "240.0.0.9", 80)
		w.try(from+" to a neighbour on the LAN", false, from, "203.0.113.50", 80)
	}
	n, err := ReadNetwork(w.fds["host"])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(n.PointToPoint, "vpn0") || slices.Contains(n.OnLink, netip.MustParsePrefix("128.105.82.0/23")) ||
		slices.Contains(n.OnLink, netip.MustParsePrefix("10.88.0.0/16")) || !slices.Contains(n.OnLink, netip.MustParsePrefix("203.0.113.0/24")) ||
		!slices.Contains(n.Refused, netip.MustParseAddr("128.105.82.1")) || slices.ContainsFunc(n.Gateways, func(g Gateway) bool { return g.Interface == "vpn0" }) {
		t.Errorf("PointToPoint %v, OnLink %v, Gateways %v, Refused %v", n.PointToPoint, n.OnLink, n.Gateways, n.Refused)
	}
	// The same addresses, allowed, show that the refusals above are the
	// rules' doing.
	reload(t, "the networks through the tunnel allowed", func(c *config) {
		c.allow = []netip.Prefix{netip.MustParsePrefix("128.104.9.0/24"), netip.MustParsePrefix("128.105.82.1/32"),
			netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4")}
	})
	for _, from := range []string{"job", "ep"} {
		w.try(from+" to an allowed network through the tunnel's far end", true, from, "128.104.9.9", 80)
		w.try(from+" to the tunnel's far end, allowed", true, from, "128.105.82.1", 80)
		w.try(from+" to the benchmarking range through the tunnel, allowed", true, from, "198.18.82.217", 80)
		w.try(from+" to the reserved range through the tunnel, allowed", true, from, "240.0.0.9", 80)
	}
	reload(t, "nothing allowed", func(c *config) { c.allow = nil })
	spreadOverTheTunnel(t, w, reload)
	var pool []netip.Addr
	reload(t, "the pool and another host through the tunnel", func(c *config) {
		pool = c.pool
		c.pool = []netip.Addr{netip.MustParseAddr("10.88.0.5")}
		c.host = []netip.Addr{netip.MustParseAddr("10.88.0.6"), netip.MustParseAddr("128.105.82.1"), netip.MustParseAddr("128.105.82.217")}
	})
	w.try("execution point to the pool", true, "ep", "10.88.0.5", 9618)
	w.try("execution point to the host at a public address through the tunnel", true, "ep", "128.105.82.217", 80)
	w.try("execution point to the host's other ports", false, "ep", "128.105.82.217", 9618)
	w.try("job to the public address through the tunnel", false, "job", "128.105.82.217", 80)
	w.try("execution point to the host in a private network", false, "ep", "10.88.0.6", 80)
	w.try("execution point to the host at the tunnel's far end", false, "ep", "128.105.82.1", 80)
	reload(t, "the host in an open network", func(c *config) { c.open = []netip.Prefix{netip.MustParsePrefix("10.88.0.0/24")} })
	w.try("execution point to the host in an open network", true, "ep", "10.88.0.6", 80)
	w.try("execution point to the host's other ports", false, "ep", "10.88.0.6", 9618)
	w.try("job to the host", false, "job", "10.88.0.6", 80)
	reload(t, "no host, and the pool as it was", func(c *config) { c.host, c.open, c.pool = nil, nil, pool })
}

// spreadOverTheTunnel: a network that a multipath route spreads over the LAN
// and the tunnel, inside a private range, and then the default route spread
// the same way. The rules refuse each outright, but for what is allowed.
func spreadOverTheTunnel(t *testing.T, w *world, reload func(*testing.T, string, func(*config))) {
	w.ip("host", "route", "replace", "10.88.0.0/16", "nexthop", "via", "203.0.113.254", "dev", "lan0", "nexthop", "dev", "vpn0")
	reload(t, "a private network over the LAN and the tunnel, one address allowed", func(c *config) {
		c.allow = []netip.Prefix{netip.MustParsePrefix("10.88.0.6/32")}
	})
	w.try("job to the allowed address over the LAN and the tunnel", true, "job", "10.88.0.6", 80)
	w.try("job to another address over the LAN and the tunnel", false, "job", "10.88.0.5", 80)
	w.ip("host", "route", "replace", "10.88.0.0/16", "dev", "vpn0")

	w.ip("host", "route", "replace", "default", "nexthop", "via", "203.0.113.254", "dev", "lan0", "nexthop", "dev", "vpn0")
	reload(t, "the default route over the LAN and the tunnel", func(c *config) { c.allow = nil })
	w.try("job to the internet over the LAN and the tunnel", false, "job", "192.0.2.80", 80)
	reload(t, "the default route over the LAN and the tunnel, the internet allowed", func(c *config) {
		c.allow = []netip.Prefix{netip.MustParsePrefix("192.0.2.80/32")}
	})
	w.try("job to the allowed internet over the LAN and the tunnel", true, "job", "192.0.2.80", 80)
	w.ip("host", "route", "replace", "default", "via", "203.0.113.254")
	reload(t, "the default route through the LAN again", func(c *config) { c.allow = nil })
	w.try("job to the internet through the LAN again", true, "job", "192.0.2.80", 80)
}

// broadcastAndMulticast: the host forwards directed broadcast and one
// multicast group, and the jobs may reach the LAN and the group, so only fib
// daddr type broadcast and multicast refuse them.
func broadcastAndMulticast(t *testing.T, w *world, reload func(*testing.T, string, func(*config))) {
	// The host forwards directed broadcast and one multicast group, and
	// the jobs may reach the LAN and the group, so only fib daddr type
	// broadcast and multicast refuse them. The café, on no bridge,
	// shows that the host does forward them.
	for _, dev := range []string{"all", "chtc-jobs0", "eth2"} {
		w.run("netns", "exec", w.prefix+"host", "sysctl", "-q", "-w", "net.ipv4.conf."+dev+".bc_forwarding=1")
	}
	w.ip("cafe", "route", "add", "203.0.113.0/24", "via", "198.51.100.1")
	// Without a route back, the LAN's reverse-path filter drops what the
	// café sends as a martian.
	w.ip("lan", "route", "add", "198.51.100.0/24", "via", "203.0.113.1")
	w.ip("cafe", "route", "add", "224.0.0.0/4", "dev", "eth0")
	w.ip("job", "route", "add", "224.0.0.0/4", "dev", "eth0")
	w.mroute("239.1.2.3", map[string]string{"chtc-jobs0": "172.30.0.2", "eth2": "198.51.100.50"})
	reload(t, "the LAN and the group open", func(c *config) {
		c.allow = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("239.0.0.0/8")}
		c.block = nil
	})
	bcast := w.udpListen("lan", 9998, "")
	if !w.heard(bcast, "cafe", "203.0.113.255", 9998) {
		t.Fatal("the host does not forward directed broadcast")
	}
	if w.heard(bcast, "job", "203.0.113.255", 9998) {
		t.Error("job to the LAN's broadcast address: heard")
	}
	w.try("job to the LAN, now open", true, "job", "203.0.113.50", 80)
	mcast := w.udpListen("lan", 9997, "239.1.2.3")
	if !w.heard(mcast, "cafe", "239.1.2.3", 9997) {
		t.Fatal("the host does not forward the multicast group")
	}
	if w.heard(mcast, "job", "239.1.2.3", 9997) {
		t.Error("job to a multicast group: heard")
	}
	reload(t, "the LAN closed again", func(c *config) { c.allow = nil })
}

// untracked: what conntrack does not follow does not enter a bridge from
// outside either.
func untracked(t *testing.T, w *world) {
	runNFT(t, w, "host", "add table inet notrack_test")
	runNFT(t, w, "host", "add chain inet notrack_test pre { type filter hook prerouting priority raw; }")
	runNFT(t, w, "host", "add rule inet notrack_test pre ip daddr 172.30.0.2 notrack")
	defer runNFT(t, w, "host", "delete table inet notrack_test")
	l := w.udpListen("job", 9996, "")
	if w.heard(l, "lan", "172.30.0.2", 9996) {
		t.Error("LAN to the job, untracked: heard")
	}
	if !w.heard(l, "job", "127.0.0.1", 9996) {
		t.Error("the job does not hear itself")
	}
}

// bridgeGateways: a route through a container on the execution point's
// bridge takes no zone there, IPv4 or IPv6.
func bridgeGateways(t *testing.T, w *world, cfg *config, kp *keeper) {
	w.ip("ep", "addr", "add", "128.104.77.1/32", "dev", "lo")
	w.ip("ep", "addr", "add", "2001:db8:77::1/128", "dev", "lo")
	w.ip("host", "route", "add", "128.104.77.0/24", "via", "172.31.0.2", "dev", "htc-ep0")
	w.ip("host", "-6", "route", "add", "2001:db8:77::/64", "via", "fd00:31::2", "dev", "htc-ep0")
	// A change of its own, so that the load waited for is one made after
	// both routes
	extra := netip.MustParsePrefix("198.51.100.99/32")
	cfg.set(func(c *config) { c.block = append(c.block, extra) })
	kp.k.Poke()
	s := kp.loaded(t, "routes through the execution point", func(s Status) bool { return slices.Contains(s.Rules.Blocked, extra) })
	if slices.Contains(s.Rules.Gateways, netip.MustParseAddr("172.31.0.2")) ||
		slices.ContainsFunc(s.Rules.Gateways6, func(g Gateway) bool { return g.Interface == "htc-ep0" }) {
		t.Errorf("gateways on the execution point's bridge: %v %v", s.Rules.Gateways, s.Rules.Gateways6)
	}
	for _, a := range []string{"128.104.77.1", "2001:db8:77::1"} {
		w.try("host through the execution point", true, "host", a, 80)
		w.try("job through the execution point", false, "job", a, 80)
	}
	w.ip("host", "route", "del", "128.104.77.0/24", "via", "172.31.0.2", "dev", "htc-ep0")
	w.ip("host", "-6", "route", "del", "2001:db8:77::/64", "via", "fd00:31::2", "dev", "htc-ep0")
	w.ip("ep", "addr", "del", "128.104.77.1/32", "dev", "lo")
	w.ip("ep", "addr", "del", "2001:db8:77::1/128", "dev", "lo")
	cfg.set(func(c *config) { c.block = slices.DeleteFunc(c.block, func(p netip.Prefix) bool { return p == extra }) })
	kp.k.Poke()
	kp.loaded(t, "no routes through the execution point", func(s Status) bool { return !slices.Contains(s.Rules.Blocked, extra) })
}

// withThem checks what the first rules the Keeper loads refuse and let
// through.
func withThem(t *testing.T, w *world, first Status) {
	if got := first.Rules.BlockedText(); got != "0.0.0.0/8,10.0.0.0/8,100.64.0.0/10,127.0.0.0/8,169.254.0.0/16,172.16.0.0/12,"+
		"172.29.0.0/24,172.30.0.0/24,172.31.0.0/24,192.0.0.0/24,192.168.0.0/16,198.18.0.0/15,203.0.113.0/24,203.0.113.254/32,"+
		"224.0.0.0/4,240.0.0.0/4" {
		t.Errorf("blocked: %s", got)
	}
	if got := first.Rules.BlockedText6(); got != "::/96,::ffff:0.0.0.0/96,::ffff:0:0:0/96,64:ff9b::/96,64:ff9b:1::/48,2001::/32,"+
		"2001:db8:1::/64,2001:db8:1::fe/128,2002::/16,fc00::/7,fd00:29::/64,fd00:30::/64,fd00:31::/64,"+
		"fe80::/10,fe80::1/128,fec0::/10,ff00::/8" {
		t.Errorf("blocked over IPv6: %s", got)
	}
	if got := fmt.Sprint(first.Rules.Gateways6); got != "[2001:db8:1::fe%lan0 fe80::1%lan0]" {
		t.Errorf("IPv6 gateways: %s", got)
	}
	for _, from := range []string{"job", "ep", "oldep"} {
		w.try("to the internet", true, from, "192.0.2.80", 80)
		w.try("to the host's bridge address", false, from, "172.30.0.1", 80)
		w.try("to the host's LAN address", false, from, "203.0.113.1", 80)
		w.try("to a neighbour on the LAN", false, from, "203.0.113.50", 80)
		w.try("to the LAN's router itself", false, from, "203.0.113.254", 80)
		w.try("to a private network further away", false, from, "10.1.2.3", 80)
		w.try("to a mail server", false, from, "192.0.2.80", 25)
	}
	w.try("job to the execution point", false, "job", "172.31.0.2", 9618)
	w.try("execution point to the job", false, "ep", "172.30.0.2", 80)
	w.try("LAN to the job", false, "lan", "172.30.0.2", 80)
	w.try("LAN to the execution point", false, "lan", "172.31.0.2", 9618)
	for _, from := range []string{"job", "ep", "oldep"} {
		w.try("to the internet over IPv6", true, from, "2001:db8:ff::80", 80)
		w.try("to the internet over IPv6, through the router's public address", true, from, "2001:db8:ee::80", 80)
		w.try("to the host's bridge address over IPv6", false, from, "fd00:30::1", 80)
		w.try("to the host's LAN address over IPv6", false, from, "2001:db8:1::1", 80)
		w.try("to a neighbour on the LAN over IPv6", false, from, "2001:db8:1::50", 80)
		w.try("to the LAN's router itself, a gateway, over IPv6", false, from, "2001:db8:1::fe", 80)
		w.try("to a unique local network further away", false, from, "fd99::3", 80)
		w.try("to a private IPv4 address through NAT64", false, from, "64:ff9b::a01:203", 80)
		w.try("to a mail server over IPv6", false, from, "2001:db8:ff::80", 25)
	}
	for _, p := range embedded {
		w.try("job to an address in a fixed range", false, "job", netip.MustParsePrefix(p).Addr().String(), 80)
	}
	w.try("job to the execution point over IPv6", false, "job", "fd00:31::2", 9618)
	w.try("execution point to the job over IPv6", false, "ep", "fd00:30::2", 80)
	w.try("LAN to the job over IPv6", false, "lan", "fd00:30::2", 80)
	w.try("host to the job over IPv6", true, "host", "fd00:30::2", 80)
	// Neighbour discovery from the bridge
	w.forgetNeighbours()
	w.try("job to the internet over IPv6, its neighbours not yet known", true, "job", "2001:db8:ff::80", 80)
	w.forgetNeighbours()
	w.try("host to the job over IPv6, its neighbours not yet known", true, "host", "fd00:30::2", 80)
	// fib daddr type local: a packet from a bridge to one of the host's
	// addresses is delivered to the host and meets the input chain, not
	// forward, so no test here can tell whether that rule is there. It
	// stays, as in the guard, for whatever route makes forward see one.
	w.try("job to the host's other address", false, "job", "203.0.113.1", 80)
	w.try("host to its LAN", true, "host", "203.0.113.50", 80)
	w.try("LAN to the host", true, "lan", "203.0.113.1", 80)
	// The host opens connections into the bridges, and the replies come
	// back through the input chain's established/related rule.
	w.try("host to the job", true, "host", "172.30.0.2", 80)
	w.try("host to the execution point", true, "host", "172.31.0.2", 9618)
	w.try("host to the earlier execution point", true, "host", "172.29.0.2", 80)
}

// whileNothingFollows gives the host a network, addresses and routers while
// no Keeper runs.
func whileNothingFollows(w *world) {
	w.ns("cafe")
	w.ip("host", "link", "add", "eth2", "type", "veth", "peer", "name", "eth0", "netns", w.prefix+"cafe")
	w.ip("host", "addr", "add", "198.51.100.1/24", "dev", "eth2")
	w.ip("host", "link", "set", "eth2", "up")
	w.ip("cafe", "addr", "add", "198.51.100.50/24", "dev", "eth0")
	w.ip("cafe", "link", "set", "eth0", "up")
	w.ip("cafe", "route", "add", "172.16.0.0/12", "via", "198.51.100.1")
	w.listen("cafe", 80)
	w.ip("host", "addr", "add", "2001:db8:2::1/64", "dev", "eth2", "nodad")
	w.ip("cafe", "addr", "add", "2001:db8:2::50/64", "dev", "eth0", "nodad")
	w.ip("host", "link", "add", "dummy0", "type", "dummy")
	w.ip("host", "addr", "add", "128.104.7.7/32", "dev", "dummy0")
	w.ip("host", "addr", "add", "2001:db8:7::7/128", "dev", "dummy0", "nodad")
	w.ip("host", "link", "set", "dummy0", "up")
	w.try("host to a neighbour on the new network over IPv6", true, "host", "2001:db8:2::50", 80)
	for _, from := range []string{"job", "ep"} {
		w.try("to a neighbour on the new network", false, from, "198.51.100.50", 80)
		w.try("to the host's new address", false, from, "128.104.7.7", 80)
		w.try("to the host's address on the new network", false, from, "198.51.100.1", 80)
		w.try("to a neighbour on the new network over IPv6", false, from, "2001:db8:2::50", 80)
		w.try("to the host's new address over IPv6", false, from, "2001:db8:7::7", 80)
	}
	w.try("job to the internet", true, "job", "192.0.2.80", 80)
	w.try("job to the internet over IPv6", true, "job", "2001:db8:ff::80", 80)
	w.ip("router", "addr", "add", "203.0.113.253/24", "dev", "eth0")
	w.ip("host", "route", "replace", "default", "via", "203.0.113.253")
	w.try("job to the internet, through a router not yet seen", false, "job", "192.0.2.80", 80)
	w.ip("router", "addr", "add", "fe80::2/64", "dev", "eth0", "nodad")
	w.ip("host", "-6", "route", "replace", "default", "via", "fe80::2", "dev", "lan0")
	w.try("host to the internet over IPv6, through the new router", true, "host", "2001:db8:ff::80", 80)
	w.try("job to the internet over IPv6, through a router not yet seen", false, "job", "2001:db8:ff::80", 80)
}

// routersSeen checks the routers that whileNothingFollows added once the
// Keeper sees them, and goes back to the first ones.
func routersSeen(t *testing.T, w *world, kp *keeper) {
	newRouter6 := Gateway{Interface: "lan0", Addr: netip.MustParseAddr("fe80::2")}
	s := kp.loaded(t, "the new router", func(s Status) bool {
		return slices.Contains(s.Rules.Gateways, netip.MustParseAddr("203.0.113.253"))
	})
	if !slices.Contains(s.Rules.Gateways6, newRouter6) {
		t.Errorf("the new IPv6 router is not a gateway: %v", s.Rules.Gateways6)
	}
	w.try("job to the internet", true, "job", "192.0.2.80", 80)
	w.try("job to the internet over IPv6", true, "job", "2001:db8:ff::80", 80)
	if !slices.Contains(s.Rules.Blocked, netip.MustParsePrefix("198.51.100.0/24")) {
		t.Errorf("the new network is not reported: %s", s.Rules.BlockedText())
	}
	for _, p := range []string{"2001:db8:2::/64", "2001:db8:7::7/128"} {
		if !slices.Contains(s.Rules.Blocked6, netip.MustParsePrefix(p)) {
			t.Errorf("%s is not reported: %s", p, s.Rules.BlockedText6())
		}
	}
	w.try("job to the old router", false, "job", "203.0.113.254", 80)
	w.try("job to a neighbour on the new network", false, "job", "198.51.100.50", 80)
	w.try("job to a neighbour on the new network over IPv6", false, "job", "2001:db8:2::50", 80)
	w.ip("host", "route", "replace", "default", "via", "203.0.113.254")
	w.ip("host", "-6", "route", "replace", "default", "via", "fe80::1", "dev", "lan0")
	kp.loaded(t, "the first routers again", func(s Status) bool {
		return !slices.Contains(s.Rules.Gateways, netip.MustParseAddr("203.0.113.253")) &&
			!slices.Contains(s.Rules.Gateways6, newRouter6)
	})
	w.try("job to the internet through the first router", true, "job", "192.0.2.80", 80)
	w.try("job to the internet over IPv6 through the first router", true, "job", "2001:db8:ff::80", 80)
}

// tamper changes the rules behind the Keeper's back in several ways, which
// it undoes.
func tamper(t *testing.T, w *world, c *nftables.Conn, kp *keeper, host int) {
	c.FlushRuleset()
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	kp.loaded(t, "after a flush", anyStatus)
	masquerade(t, host) // as Docker does when it starts again
	w.try("job to a neighbour on the LAN, after the flush", false, "job", "203.0.113.50", 80)
	w.try("job to the internet, after the flush", true, "job", "192.0.2.80", 80)

	tbl := &nftables.Table{Name: Table, Family: nftables.TableFamilyINet}
	rules, err := c.GetRules(tbl, &nftables.Chain{Name: chainForward, Table: tbl})
	if err != nil || len(rules) == 0 {
		t.Fatalf("the forward chain: %v, %d rules", err, len(rules))
	}
	if err := c.DelRule(rules[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	kp.loaded(t, "after a rule was removed", anyStatus)
	w.try("job to a neighbour on the LAN, after a rule was removed", false, "job", "203.0.113.50", 80)

	gateways := &nftables.Set{Table: tbl, Name: setGateways, KeyType: ifIPv4}
	if err := c.SetAddElements(gateways, []nftables.SetElement{{Key: append(ifname("lan0"), 203, 0, 113, 50)}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	kp.loaded(t, "after an element was added", anyStatus)
	w.try("job to a neighbour on the LAN, after an element was added", false, "job", "203.0.113.50", 80)

	gateways6 := &nftables.Set{Table: tbl, Name: setGateways6, KeyType: ifIPv6}
	key := append(ifname("lan0"), netip.MustParseAddr("2001:db8:1::50").AsSlice()...)
	if err := c.SetAddElements(gateways6, []nftables.SetElement{{Key: key}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	kp.loaded(t, "after an IPv6 gateway was added", anyStatus)
	w.try("job to a neighbour on the LAN over IPv6, after an IPv6 gateway was added", false, "job", "2001:db8:1::50", 80)

	// A dormant table is in the kernel but its chains are off the hooks.
	runNFT(t, w, "host", "add", "table", "inet", Table, "{ flags dormant; }")
	kp.loaded(t, "after the table was made dormant", anyStatus)
	w.try("job to a neighbour on the LAN, after the table was made dormant", false, "job", "203.0.113.50", 80)
	w.try("job to the host, after the table was made dormant", false, "job", "172.30.0.1", 80)
}

// withoutIPv6Rules loads the rules without each of their IPv6 rules in turn,
// with no Keeper to put it back, and checks that something they refuse is
// then reached, or something they let through is not.
func withoutIPv6Rules(t *testing.T, w *world, host int) {
	cfg := &config{
		pool:      []netip.Addr{netip.MustParseAddr("2001:db8:1::50")},
		allow:     []netip.Prefix{netip.MustParsePrefix("fd99::/64")},
		resolvers: "nameserver 2001:db8:1::50\n",
	}
	spec, err := cfg.spec(host, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kernel := &NFTables{NetNS: host}
	defer func() {
		if err := kernel.Remove(nil); err != nil {
			t.Error(err)
		}
	}()
	for _, m := range []struct {
		rule        string
		drop        func(Rule) bool
		forget      bool // the neighbours first
		role, addr  string
		port        int
		withTheRule bool
	}{
		{"ip6 daddr @blocked6", func(r Rule) bool { return r.DAddr6 == setBlocked6 }, false, "job", "64:ff9b::a01:203", 80, false},
		{"oifname . ip6 daddr @gateways6", func(r Rule) bool { return r.IfDAddr6 == setGateways6 }, false, "job", "2001:db8:1::fe", 80, false},
		{"oifname . rt ip6 nexthop @gateways6", func(r Rule) bool { return r.IfNexthop6 != "" }, false, "job", "2001:db8:ff::80", 80, true},
		{"nd-neighbor-solicit", func(r Rule) bool { return r.ND == NDSolicit }, true, "job", "2001:db8:ff::80", 80, true},
		{"nd-neighbor-advert", func(r Rule) bool { return r.ND == NDAdvert }, true, "host", "fd00:30::2", 80, true},
		{"the pool", func(r Rule) bool { return r.DAddr6 == "reach6_ep_2" }, false, "ep", "2001:db8:1::50", 9618, true},
		{"the name servers", func(r Rule) bool { return r.DAddr6 == "reach6_jobs_1" }, false, "job", "2001:db8:1::50", 53, true},
		{"the nets", func(r Rule) bool { return r.DAddr6 == "reach6_jobs_2" }, false, "job", "fd99::3", 80, true},
	} {
		for _, with := range []bool{true, false} {
			r, err := Compile(spec)
			if err != nil {
				t.Fatal(err)
			}
			dropped := 0
			if !with {
				for i := range r.Chains {
					n := len(r.Chains[i].Rules)
					r.Chains[i].Rules = slices.DeleteFunc(r.Chains[i].Rules, m.drop)
					dropped += n - len(r.Chains[i].Rules)
				}
				if dropped == 0 {
					t.Fatalf("no rule %s", m.rule)
				}
			}
			if err := kernel.Load(r); err != nil {
				t.Fatal(err)
			}
			if m.forget {
				w.forgetNeighbours()
			}
			what := fmt.Sprintf("with %s", m.rule)
			if !with {
				what = fmt.Sprintf("without %s (%d rules)", m.rule, dropped)
			}
			w.try(what, m.withTheRule == with, m.role, m.addr, m.port)
		}
	}
}

// withoutIPv6Gateway takes the host's IPv6 gateways away, leaving a default
// route without one, and gives them back.
func withoutIPv6Gateway(t *testing.T, w *world, kp *keeper) {
	// The router answers for the internet's address on the LAN, so that the
	// host reaches it without a gateway.
	w.run("netns", "exec", w.prefix+"router", "sysctl", "-q", "-w", "net.ipv6.conf.all.forwarding=1",
		"net.ipv6.conf.all.proxy_ndp=1", "net.ipv6.neigh.eth0.proxy_delay=0")
	w.ip("router", "-6", "neigh", "add", "proxy", "2001:db8:ff::80", "dev", "eth0")
	w.ip("host", "-6", "route", "del", "default", "via", "fe80::1", "dev", "lan0")
	w.ip("host", "-6", "route", "del", "2001:db8:ee::/48", "via", "2001:db8:1::fe")
	w.ip("host", "-6", "route", "add", "default", "dev", "lan0")
	s := kp.loaded(t, "no IPv6 gateway", func(s Status) bool { return len(s.Rules.Gateways6) == 0 })
	if len(s.Rules.Gateways) == 0 {
		t.Error("the IPv4 gateway went too")
	}
	w.try("host to the internet over IPv6, without a gateway", true, "host", "2001:db8:ff::80", 80)
	w.try("job to the internet over IPv6, without a gateway", false, "job", "2001:db8:ff::80", 80)
	w.try("job to the internet over IPv4, without an IPv6 gateway", true, "job", "192.0.2.80", 80)
	w.ip("host", "-6", "route", "del", "default", "dev", "lan0")
	w.ip("router", "-6", "neigh", "del", "proxy", "2001:db8:ff::80", "dev", "eth0")
	w.ip("host", "-6", "route", "add", "default", "via", "fe80::1", "dev", "lan0")
	w.ip("host", "-6", "route", "add", "2001:db8:ee::/48", "via", "2001:db8:1::fe")
	kp.loaded(t, "the IPv6 gateways again", func(s Status) bool { return len(s.Rules.Gateways6) == 2 })
	w.try("job to the internet over IPv6, with a gateway again", true, "job", "2001:db8:ff::80", 80)
	w.try("job to the internet over IPv6 through the router's public address", true, "job", "2001:db8:ee::80", 80)
}

// sameAsNFT loads Text with nft in a namespace of its own and compares nft's
// listing of both tables.
func sameAsNFT(t *testing.T, w *world, host int) {
	nft, err := exec.LookPath("nft")
	if err != nil {
		t.Skip("needs nft")
	}
	spec, err := (&config{
		pool: []netip.Addr{netip.MustParseAddr("192.0.2.80"), netip.MustParseAddr("2001:db8:1::50")},
		host: []netip.Addr{netip.MustParseAddr("2001:db8:ff::80")},
		allow: []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24"), netip.MustParsePrefix("192.0.2.0/25"),
			netip.MustParsePrefix("fd99::/64"), netip.MustParsePrefix("2001:db8:ee::/48")},
		block: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/9"), netip.MustParsePrefix("198.51.100.0/24"),
			netip.MustParsePrefix("2001:db8:bad::/48")},
		resolvers: "nameserver 203.0.113.50\nnameserver 192.0.2.53\nnameserver 2001:db8:1::50\n",
	}).spec(host, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Gateways6) == 0 || !slices.ContainsFunc(r.Sets, func(s Set) bool { return s.Name == "reach6_ep_2" }) {
		t.Fatalf("no IPv6 to compare: %v", r.Sets)
	}
	w.ns("a")
	w.ns("b")
	if err := (&NFTables{NetNS: w.fds["a"]}).Load(r); err != nil {
		t.Fatal(err)
	}
	load := exec.CommandContext(t.Context(), "ip", "netns", "exec", w.prefix+"b", nft, "-f", "-") // #nosec G204
	load.Stdin = bytes.NewBufferString(Text(r))
	if out, err := load.CombinedOutput(); err != nil {
		t.Fatalf("nft -f: %v\n%s\n%s", err, out, Text(r))
	}
	list := func(role string, args ...string) string {
		out, err := exec.CommandContext(t.Context(), "ip", append([]string{"netns", "exec", w.prefix + role, nft}, args...)...).CombinedOutput() // #nosec G204
		if err != nil {
			t.Fatalf("nft list in %s: %v\n%s", role, err, out)
		}
		return string(out)
	}
	// nft sorts the elements it lists, but not those it shows with
	// --debug=netlink, in a hash set's order.
	noElements := func(s string) string {
		var keep []string
		for line := range strings.Lines(s) {
			if !strings.HasPrefix(strings.TrimSpace(line), "element ") {
				keep = append(keep, line)
			}
		}
		return strings.Join(keep, "")
	}
	for _, args := range [][]string{{"list", "table", "inet", Table}, {"--debug=netlink", "list", "table", "inet", Table}} {
		a, b := list("a", args...), list("b", args...)
		if args[0] != "list" {
			a, b = noElements(a), noElements(b)
		}
		if a != b {
			t.Errorf("nft %v differs:\nloaded here:\n%s\nloaded by nft:\n%s", args, a, b)
		}
	}
	for _, role := range []string{"a", "b"} {
		has, err := (&NFTables{NetNS: w.fds[role]}).Has(r)
		if err != nil || !has {
			t.Errorf("Has in %s: %t, %v", role, has, err)
		}
	}
	runNFT(t, w, "b", "add", "table", "inet", Table, "{ flags dormant; }")
	if d, err := (&NFTables{NetNS: w.fds["b"]}).Diff(r); err != nil || !strings.HasPrefix(d, "table 1:") {
		t.Errorf("a dormant table: %q, %v", d, err)
	}
	other := *spec
	other.BlockPorts = nil
	r2, err := Compile(&other)
	if err != nil {
		t.Fatal(err)
	}
	if has, err := (&NFTables{NetNS: w.fds["a"]}).Has(r2); err != nil || has {
		t.Errorf("Has with other rules: %t, %v", has, err)
	}
	if err := (&NFTables{NetNS: w.fds["a"]}).Remove(nil); err != nil {
		t.Fatal(err)
	}
	if has, err := (&NFTables{NetNS: w.fds["a"]}).Has(r); err != nil || has {
		t.Errorf("Has after Remove: %t, %v", has, err)
	}
}

// runNFT runs nft in a namespace.
func runNFT(t *testing.T, w *world, role string, args ...string) {
	t.Helper()
	path, err := exec.LookPath("nft")
	if err != nil {
		t.Skip("needs nft")
	}
	out, err := exec.CommandContext(t.Context(), "ip", append([]string{"netns", "exec", w.prefix + role, path}, args...)...).CombinedOutput() // #nosec G204
	if err != nil {
		t.Fatalf("nft %v: %v\n%s", args, err, out)
	}
}

// TestWatcherStops: a Watcher whose socket fails stops, closes Changes and
// says why.
func TestWatcherStops(t *testing.T) {
	w := newWorld(t)
	w.ns("watch")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watcher, err := Watch(ctx, w.fds["watch"])
	if err != nil {
		t.Fatal(err)
	}
	_ = watcher.conns[0].Close()
	deadline := time.After(10 * time.Second)
	for open := true; open; {
		select {
		case _, open = <-watcher.Changes():
		case <-deadline:
			t.Fatal("Changes is not closed")
		}
	}
	if watcher.Err() == nil {
		t.Error("no error")
	}
	watcher.Close()
}

// dnat sends the host's port 8080 to 192.0.2.80:80, which the jobs may
// reach, as Docker does for a published port; only the rule for published
// ports refuses it.
func dnat(t *testing.T, host int) {
	t.Helper()
	c, err := nftables.New(nftables.WithNetNSFd(host))
	if err != nil {
		t.Fatal(err)
	}
	tbl := c.AddTable(&nftables.Table{Name: "published", Family: nftables.TableFamilyIPv4})
	pre := c.AddChain(&nftables.Chain{
		Name: "pre", Table: tbl, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	c.AddRule(&nftables.Rule{Table: tbl, Chain: pre, Exprs: []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.BigEndian.AppendUint16(nil, 8080)},
		&expr.Immediate{Register: 1, Data: []byte{192, 0, 2, 80}},
		&expr.Immediate{Register: 2, Data: binary.BigEndian.AppendUint16(nil, 80)},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
	}})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
}

// masquerade gives what leaves the host from fd00::/8, other than to a
// bridge, the host's address, as Docker does.
func masquerade(t *testing.T, host int) {
	t.Helper()
	c, err := nftables.New(nftables.WithNetNSFd(host))
	if err != nil {
		t.Fatal(err)
	}
	tbl := c.AddTable(&nftables.Table{Name: "masquerade", Family: nftables.TableFamilyIPv6})
	post := c.AddChain(&nftables.Chain{
		Name: "post", Table: tbl, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
	})
	exprs := []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 8, Len: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0xfd}},
	}
	for _, b := range []string{"chtc-jobs0", "htc-ep0", "chtc-ep0"} {
		exprs = append(exprs, &expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ifname(b)})
	}
	c.AddRule(&nftables.Rule{Table: tbl, Chain: post, Exprs: append(exprs, &expr.Masq{})})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
}
