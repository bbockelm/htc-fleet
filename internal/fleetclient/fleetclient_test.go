package fleetclient

import "testing"

func TestService(t *testing.T) {
	for _, c := range [][2]string{
		{"https://fleet.example.org/", "https://fleet.example.org"},
		{" https://fleet.example.org ", "https://fleet.example.org"},
		{"http://127.0.0.1:8001", "http://127.0.0.1:8001"},
		{"http://[::1]:8380/", "http://[::1]:8380"},
		{"http://localhost:8380", "http://localhost:8380"},
	} {
		if got, err := Service(c[0]); err != nil || got != c[1] {
			t.Errorf("%q: %q %v", c[0], got, err)
		}
	}
	for _, in := range []string{"http://fleet.example.org", "http://10.0.0.1", "http://127.0.0.1.example.org", "ftp://fleet.example.org",
		"fleet.example.org", "https://fleet.example.org/?x=1", "https://"} {
		if got, err := Service(in); err == nil {
			t.Errorf("%q was taken as %q", in, got)
		}
	}
}
