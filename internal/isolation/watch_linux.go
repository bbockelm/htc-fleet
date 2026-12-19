package isolation

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// ReadNetwork lists the IPv4 and IPv6 routes of every table, the
// interfaces' names and flags, and the far ends of their point-to-point
// addresses, as the kernel has them now, in the network namespace
// NetNS (zero: the caller's), and works out what the rules need of them. A
// route over a nexthop object (RTA_NH_ID), without nexthop_compat_mode,
// names no interface: it counts as one through a point-to-point interface,
// so no gateway of it is a way out and traffic over it is refused.
func ReadNetwork(netns int) (Network, error) {
	c, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{NetNS: netns})
	if err != nil {
		return Network{}, fmt.Errorf("listing the routes: %w", err)
	}
	defer func() { _ = c.Close() }()
	dump := func(kind netlink.HeaderType, size int) ([]netlink.Message, bool, error) {
		msgs, err := c.Execute(netlink.Message{
			Header: netlink.Header{Type: kind, Flags: netlink.Request | netlink.Dump},
			Data:   make([]byte, size), // family AF_UNSPEC: every family
		})
		interrupted := false
		for _, m := range msgs {
			interrupted = interrupted || m.Header.Flags&netlink.DumpInterrupted != 0
		}
		return msgs, interrupted, err
	}
	for range 10 {
		msgs, interrupted, err := dump(unix.RTM_GETROUTE, rtmsgLen)
		if err != nil {
			return Network{}, fmt.Errorf("listing the routes: %w", err)
		}
		var routes []route
		for _, m := range msgs {
			if m.Header.Type != unix.RTM_NEWROUTE {
				continue
			}
			r, ok, err := parseRoute(m.Data)
			if err != nil {
				return Network{}, fmt.Errorf("listing the routes: %w", err)
			}
			if ok {
				routes = append(routes, r)
			}
		}
		links, linksInterrupted, err := dump(unix.RTM_GETLINK, ifinfoLen)
		if err != nil {
			return Network{}, fmt.Errorf("listing the interfaces: %w", err)
		}
		found := map[int32]link{}
		for _, m := range links {
			if m.Header.Type != unix.RTM_NEWLINK {
				continue
			}
			index, l, err := parseLink(m.Data)
			if err != nil {
				return Network{}, fmt.Errorf("listing the interfaces: %w", err)
			}
			found[index] = l
		}
		addrs, addrsInterrupted, err := dump(unix.RTM_GETADDR, ifaddrLen)
		if err != nil {
			return Network{}, fmt.Errorf("listing the addresses: %w", err)
		}
		var ends []farEnd
		for _, m := range addrs {
			if m.Header.Type != unix.RTM_NEWADDR {
				continue
			}
			e, ok, err := parseAddr(m.Data)
			if err != nil {
				return Network{}, fmt.Errorf("listing the addresses: %w", err)
			}
			if ok {
				ends = append(ends, e)
			}
		}
		if !interrupted && !linksInterrupted && !addrsInterrupted {
			return networkOf(routes, found, ends), nil
		}
	}
	return Network{}, errors.New("the routes kept changing while they were listed")
}

// Watcher follows what can change the rules: the kernel's links, IPv4 and
// IPv6 addresses and routes, and changes to the table. Changes gets a value,
// without waiting for a reader, after each batch of news; values do not
// queue. Notifications that the kernel could not deliver count as news. When
// a socket fails, the Watcher stops and closes Changes; Err says why.
type Watcher struct {
	changes  chan struct{}
	conns    []*netlink.Conn
	stop     context.CancelFunc
	done     sync.WaitGroup
	finished chan struct{}
	mu       sync.Mutex
	err      error
}

// From linux/rtnetlink.h and linux/netfilter/nfnetlink.h.
const (
	rtmgrpLink      = 0x1
	rtmgrpIPv4Addr  = 0x10
	rtmgrpIPv4Route = 0x40
	rtmgrpIPv6Addr  = 0x100
	rtmgrpIPv6Route = 0x400
	nfnlgrpNFTables = 7
	nftaTableName   = 1 // every object's message names its table first
	rcvBuf          = 4 << 20
)

// Watch subscribes, in the network namespace netns (zero: the caller's), to
// route, address and link changes and to nftables' notifications. The
// subscriptions are open when it returns: a listing made afterwards misses
// no change. It stops when ctx ends or Close is called.
func Watch(ctx context.Context, netns int) (*Watcher, error) {
	routes, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{
		NetNS: netns, Groups: rtmgrpLink | rtmgrpIPv4Addr | rtmgrpIPv4Route | rtmgrpIPv6Addr | rtmgrpIPv6Route,
	})
	if err != nil {
		return nil, fmt.Errorf("following the routes: %w", err)
	}
	tables, err := netlink.Dial(unix.NETLINK_NETFILTER, &netlink.Config{NetNS: netns})
	if err == nil {
		if err = tables.JoinGroup(nfnlgrpNFTables); err != nil {
			_ = tables.Close()
		}
	}
	if err != nil {
		_ = routes.Close()
		return nil, fmt.Errorf("following nftables: %w", err)
	}
	ctx, stop := context.WithCancel(ctx)
	w := &Watcher{changes: make(chan struct{}, 1), conns: []*netlink.Conn{routes, tables}, stop: stop, finished: make(chan struct{})}
	for _, c := range w.conns {
		bigBuffer(c)
	}
	w.done.Add(3)
	go func() {
		defer w.done.Done()
		<-ctx.Done()
		for _, c := range w.conns {
			_ = c.Close() // ends Receive
		}
	}()
	go w.read(ctx, routes, func([]netlink.Message) bool { return true })
	go w.read(ctx, tables, ownTable())
	go func() {
		w.done.Wait()
		close(w.changes)
		close(w.finished)
	}()
	return w, nil
}

// Follow is Watch for Keeper.Watch.
func Follow(netns int) func(context.Context) (Changes, error) {
	return func(ctx context.Context) (Changes, error) {
		w, err := Watch(ctx, netns)
		if err != nil {
			return nil, err
		}
		return w, nil
	}
}

// Changes is where news comes. It is closed once the Watcher has stopped.
func (w *Watcher) Changes() <-chan struct{} { return w.changes }

// Err says why the Watcher stopped following, once it has.
func (w *Watcher) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close stops following and waits until the Watcher's goroutines have
// returned.
func (w *Watcher) Close() {
	w.stop()
	<-w.finished
}

func (w *Watcher) news() {
	select {
	case w.changes <- struct{}{}:
	default:
	}
}

// read passes on what a socket says until ctx ends or it fails.
func (w *Watcher) read(ctx context.Context, c *netlink.Conn, relevant func([]netlink.Message) bool) {
	defer w.done.Done()
	for {
		msgs, err := c.Receive()
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, unix.ENOBUFS):
			w.news() // lost: anything may have changed
		case err != nil:
			w.mu.Lock()
			w.err = err
			w.mu.Unlock()
			w.stop() // and Changes is closed
			return
		case relevant(msgs):
			w.news()
		}
	}
}

// ownTable is whether nftables' notifications are about this table, in a
// transaction that touches it: a message of family inet whose table is this
// one.
func ownTable() func([]netlink.Message) bool {
	touched := false
	return func(msgs []netlink.Message) bool {
		news := false
		for _, m := range msgs {
			if m.Header.Type>>8 != unix.NFNL_SUBSYS_NFTABLES {
				continue
			}
			kind := m.Header.Type & 0xff
			if kind == unix.NFT_MSG_NEWGEN {
				news = news || touched
				touched = false
				continue
			}
			if len(m.Data) < 4 || m.Data[0] != unix.NFPROTO_INET {
				continue
			}
			ad, err := netlink.NewAttributeDecoder(m.Data[4:])
			if err != nil {
				continue
			}
			for ad.Next() {
				if ad.Type() == nftaTableName {
					touched = touched || ad.String() == Table
					break
				}
			}
		}
		return news
	}
}

// bigBuffer gives a socket room for a burst of notifications, past the
// system's limit if allowed.
func bigBuffer(c *netlink.Conn) {
	raw, err := c.SyscallConn()
	if err == nil {
		var serr error
		err = raw.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, rcvBuf)
		})
		if err == nil && serr == nil {
			return
		}
	}
	_ = c.SetReadBuffer(rcvBuf)
}
