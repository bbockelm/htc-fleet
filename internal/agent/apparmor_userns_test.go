package agent

import (
	"os"
	"strings"
	"testing"
)

// Ubuntu 22.04's AppArmor cannot parse the rule for user namespaces; the
// execution point's profile, without it, is otherwise the same.
func TestWithoutUserns(t *testing.T) {
	in := "profile htc-x {\n  network,\n  userns,\n    userns create,\n  # userns, in a comment stays\n  usernsfoo,\n}\n"
	want := "profile htc-x {\n  network,\n  # userns, in a comment stays\n  usernsfoo,\n}\n"
	if got := withoutUserns(in); got != want {
		t.Errorf("withoutUserns:\n%s\nwant:\n%s", got, want)
	}

	data, err := os.ReadFile("../../spark/release/ep.apparmor")
	if err != nil {
		t.Fatal(err)
	}
	ep := string(data)
	out := withoutUserns(ep)
	if !strings.Contains(ep, "\n  userns,\n") || strings.Contains(out, "\n  userns,\n") {
		t.Errorf("ep.apparmor keeps its userns rule, or had none:\n%s", out)
	}
	if strings.Count(ep, "\n")-strings.Count(out, "\n") != 1 {
		t.Errorf("withoutUserns dropped more than the rule from ep.apparmor")
	}
}
