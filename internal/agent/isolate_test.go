package agent

import (
	"context"
	"net/netip"
	"slices"
	"testing"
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
