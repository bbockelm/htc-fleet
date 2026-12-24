package dockerproxy

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Handed is an open file that the next run of the agent takes over: a
// component's listener, or one end of a stream.
type Handed struct {
	Name string
	File *os.File
}

// The names of handed files: "jd.l.COMPONENT" for a listener, and
// "jd.s.N.HOW.c" and "jd.s.N.HOW.u" for the client's and Docker's ends of a
// stream. HOW is "p" for an answer with nothing to send back, or "d", "u" or
// "du" for a stream both ways, with the directions still open.
const (
	listenerPrefix = "jd.l."
	splicePrefix   = "jd.s."
)

func listenerName(component string) string { return listenerPrefix + component }

// HandOff stops serving, and returns the listeners and the streams for the
// next run of the agent. Requests that are under way get up to limit to
// become streams or end; what is left after that is closed.
func (m *Manager) HandOff(limit time.Duration) []Handed {
	var out []Handed
	m.mu.Lock()
	for name, s := range m.servers {
		if f, err := s.ln.File(); err == nil {
			out = append(out, Handed{listenerName(name), f})
		}
		s.close(false)
		delete(m.servers, name)
	}
	for name, ln := range m.inherited {
		if f, err := ln.File(); err == nil {
			out = append(out, Handed{listenerName(name), f})
		}
		_ = ln.Close()
		delete(m.inherited, name)
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.handlers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
	m.mu.Lock()
	m.closed = true
	var splices []*splice
	for sp := range m.splices {
		splices = append(splices, sp)
	}
	m.mu.Unlock()
	for i, sp := range splices {
		down, up, ok := sp.pause(5 * time.Second)
		if !ok {
			sp.closeAll()
			continue
		}
		how := "p"
		if sp.duplex {
			how = ""
			if down {
				how += "d"
			}
			if up {
				how += "u"
			}
		}
		cf, err1 := sp.client.File()
		uf, err2 := sp.upstream.File()
		if err1 == nil && err2 == nil {
			name := fmt.Sprintf("%s%d.%s", splicePrefix, i, how)
			out = append(out, Handed{name + ".c", cf}, Handed{name + ".u", uf})
		} else {
			closeFiles(cf, uf)
		}
		sp.closeAll() // these copies only: the files keep the connections
	}
	return out
}

func closeFiles(files ...*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

// Inherit takes over what HandOff gave the run before this one. Listeners
// wait for Serve; streams go on at once.
func (m *Manager) Inherit(files []Handed) {
	type pair struct {
		c, u *os.File
		how  string
	}
	pairs := map[string]*pair{}
	for _, h := range files {
		switch {
		case strings.HasPrefix(h.Name, listenerPrefix):
			component := strings.TrimPrefix(h.Name, listenerPrefix)
			l, err := net.FileListener(h.File)
			_ = h.File.Close()
			ul, ok := l.(*net.UnixListener)
			if err != nil || !ok {
				if l != nil {
					_ = l.Close()
				}
				continue
			}
			m.mu.Lock()
			if old := m.inherited[component]; old != nil || m.servers[component] != nil {
				_ = ul.Close()
			} else {
				ul.SetUnlinkOnClose(false)
				m.inherited[component] = ul
			}
			m.mu.Unlock()
		case strings.HasPrefix(h.Name, splicePrefix) && (strings.HasSuffix(h.Name, ".c") || strings.HasSuffix(h.Name, ".u")):
			key := h.Name[:len(h.Name)-2]
			p := pairs[key]
			if p == nil {
				p = &pair{how: key[strings.LastIndex(key, ".")+1:]}
				pairs[key] = p
			}
			if strings.HasSuffix(h.Name, ".c") {
				closeFiles(p.c)
				p.c = h.File
			} else {
				closeFiles(p.u)
				p.u = h.File
			}
		default:
			_ = h.File.Close()
		}
	}
	for _, p := range pairs {
		m.resume(p.c, p.u, p.how)
	}
}

// resume starts a stream again from its two ends.
func (m *Manager) resume(cf, uf *os.File, how string) {
	defer closeFiles(cf, uf)
	if cf == nil || uf == nil || !slices.Contains([]string{"p", "d", "u", "du"}, how) {
		return
	}
	cc, err1 := net.FileConn(cf)
	uc, err2 := net.FileConn(uf)
	c, ok1 := cc.(*net.UnixConn)
	u, ok2 := uc.(*net.UnixConn)
	if err1 != nil || err2 != nil || !ok1 || !ok2 {
		for _, conn := range []net.Conn{cc, uc} {
			if conn != nil {
				_ = conn.Close()
			}
		}
		return
	}
	sp := &splice{m: m, client: c, upstream: u, duplex: how != "p"}
	if how == "p" {
		sp.run(true, true)
		return
	}
	sp.run(strings.Contains(how, "d"), strings.Contains(how, "u"))
}

// envHandOff names the files that an agent passes to itself when it starts
// again in the same process: NAME=FD, separated by commas.
const envHandOff = "HTC_ZYGOTE_HANDED"

// ForExec readies files for the program that this process becomes: they
// stay open, and the returned NAME=VALUE tells it which they are.
func ForExec(files []Handed) (string, error) {
	var parts []string
	for _, h := range files {
		fd := int(h.File.Fd())
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
			return "", err
		}
		parts = append(parts, h.Name+"="+strconv.Itoa(fd))
	}
	return envHandOff + "=" + strings.Join(parts, ","), nil
}

// Inherited returns the files passed to this run: by the run before it in
// the same process, or by systemd from its store. It takes their names out
// of the environment, so that they are not passed on.
func Inherited() []Handed {
	var out []Handed
	add := func(name string, fd int) {
		if fd < 3 {
			return
		}
		unix.CloseOnExec(fd)
		out = append(out, Handed{Name: name, File: os.NewFile(uintptr(fd), name)})
	}
	if v := os.Getenv(envHandOff); v != "" {
		for _, item := range strings.Split(v, ",") {
			name, fd, _ := strings.Cut(item, "=")
			if n, err := strconv.Atoi(fd); err == nil {
				add(name, n)
			}
		}
	}
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) {
		n, _ := strconv.Atoi(os.Getenv("LISTEN_FDS"))
		names := strings.Split(os.Getenv("LISTEN_FDNAMES"), ":")
		for i := range n {
			if i < len(names) && strings.HasPrefix(names[i], "jd.") {
				add(names[i], 3+i)
			} else {
				_ = unix.Close(3 + i)
			}
		}
	}
	for _, k := range []string{envHandOff, "LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(k)
	}
	return out
}

// UseServiceManager keeps each listener with systemd too, when systemd runs
// the agent, so that a listener outlasts even a crash. Streams handed to the
// next run, and listeners taken from systemd, are put back in order.
func (m *Manager) UseServiceManager(taken []Handed) {
	if os.Getenv("NOTIFY_SOCKET") == "" {
		return
	}
	m.stored = func(name string, f *os.File) error { return notify("FDSTORE=1\nFDNAME="+name, f) }
	m.unstored = func(name string) { _ = notify("FDSTOREREMOVE=1\nFDNAME=" + name) }
	// What was taken is no longer the store's; listeners go back once each.
	for _, h := range taken {
		m.unstored(h.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, ln := range m.inherited {
		m.store(name, ln)
	}
}

// Store gives streams to systemd for the next run of the agent. Listeners
// are there already.
func Store(files []Handed) error {
	var errs []error
	for _, h := range files {
		if strings.HasPrefix(h.Name, splicePrefix) {
			errs = append(errs, notify("FDSTORE=1\nFDNAME="+h.Name, h.File))
		}
	}
	return errors.Join(errs...)
}

// notify sends a message to systemd, with files. The socket is not
// connected: Go refuses WriteMsgUnix on a connected datagram socket.
func notify(state string, files ...*os.File) error {
	address := os.Getenv("NOTIFY_SOCKET")
	if address == "" {
		return errors.New("no service manager")
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	unix.CloseOnExec(fd)
	var rights []byte
	if len(files) > 0 {
		fds := make([]int, len(files))
		for i, f := range files {
			fds[i] = int(f.Fd())
		}
		rights = unix.UnixRights(fds...)
	}
	// An address that starts with @ is in the abstract namespace; the
	// package turns the @ into the leading zero byte.
	if err := unix.Sendmsg(fd, []byte(state), rights, &unix.SockaddrUnix{Name: address}, 0); err != nil {
		return fmt.Errorf("notify %s: %w", address, err)
	}
	for _, f := range files {
		runtime.KeepAlive(f)
	}
	return nil
}
