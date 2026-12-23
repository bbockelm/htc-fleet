package network

import "testing"

// macOS says what the path costs before the first answer.
func TestMeteredAsksMacOS(t *testing.T) {
	metered := Metered()
	if !seen() {
		t.Error("macOS has not said what the network costs")
	}
	t.Logf("metered: %v", metered)
}
