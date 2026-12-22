//go:build windows

package winsvc

import "testing"

// The Network List Manager answers through the method table and GUIDs in
// cost.go. Any machine with a network has a cost other than unknown.
func TestNetworkCost(t *testing.T) {
	cost, err := networkCost()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cost %#x", cost)
	if cost == 0 {
		t.Error("the cost is unknown")
	}
}
