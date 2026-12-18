package agent

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// TestLookupHost: both families, IPv4 first, and none when the lookup cannot
// finish.
func TestLookupHost(t *testing.T) {
	got := lookupHost(t.Context(), "localhost")
	v4 := slices.IndexFunc(got, netip.Addr.Is4)
	v6 := slices.IndexFunc(got, netip.Addr.Is6)
	if v4 < 0 || v6 < 0 || v4 > v6 || !slices.IsSortedFunc(got, netip.Addr.Compare) {
		t.Errorf("localhost: %v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := lookupHost(ctx, "localhost"); got != nil {
		t.Errorf("with the context ended: %v", got)
	}
}

// family is how a fakeResolver answers for one family: after delay, with
// addrs and err; never if delay is negative.
type family struct {
	delay time.Duration
	addrs []string
	err   error
}

type fakeResolver map[string]family

func (r fakeResolver) LookupNetIP(ctx context.Context, network, _ string) ([]netip.Addr, error) {
	f := r[network]
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var after <-chan time.Time
	if f.delay >= 0 {
		after = time.After(f.delay)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-after:
	}
	out := []netip.Addr{}
	for _, a := range f.addrs {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, f.err
}

// TestLookupFamilies: a family that fails or is not answered in time adds
// none and keeps the other's; each family has lookupLimit of its own.
func TestLookupFamilies(t *testing.T) {
	never := family{delay: -1}
	almost := lookupLimit - time.Second
	for _, c := range []struct {
		name  string
		r     fakeResolver
		want  []string
		takes time.Duration
	}{
		{"both", fakeResolver{
			"ip4": {addrs: []string{"192.0.2.81", "192.0.2.80", "192.0.2.80"}},
			"ip6": {addrs: []string{"2001:db8::80", "::ffff:192.0.2.9", "fe80::1%eth0"}},
		}, []string{"192.0.2.80", "192.0.2.81", "2001:db8::80"}, 0},
		{"AAAA unanswered", fakeResolver{"ip4": {addrs: []string{"192.0.2.80"}}, "ip6": never},
			[]string{"192.0.2.80"}, lookupLimit},
		{"A unanswered", fakeResolver{"ip4": never, "ip6": {addrs: []string{"2001:db8::80"}}},
			[]string{"2001:db8::80"}, lookupLimit},
		{"AAAA fails", fakeResolver{"ip4": {addrs: []string{"192.0.2.80"}}, "ip6": {err: errors.New("no such host")}},
			[]string{"192.0.2.80"}, 0},
		{"both slow", fakeResolver{
			"ip4": {delay: almost, addrs: []string{"192.0.2.80"}},
			"ip6": {delay: almost, addrs: []string{"2001:db8::80"}},
		}, []string{"192.0.2.80", "2001:db8::80"}, almost},
		{"neither", fakeResolver{"ip4": never, "ip6": never}, nil, lookupLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := lookupFamilies(t.Context(), c.r, "cm.test")
				took := time.Since(start)
				var want []netip.Addr
				for _, a := range c.want {
					want = append(want, netip.MustParseAddr(a))
				}
				if !slices.Equal(got, want) || took != c.takes {
					t.Errorf("%v after %v, want %v after %v", got, took, want, c.takes)
				}
			})
		})
	}
}
