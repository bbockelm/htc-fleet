package fleetclient

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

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

// A redirect is followed only on the service itself, so that the token goes
// nowhere else.
func TestRedirects(t *testing.T) {
	var elsewhere atomic.Int32
	other := func(tls bool) *httptest.Server {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			elsewhere.Add(1)
			_, _ = w.Write([]byte("[]"))
		})
		if tls {
			s := httptest.NewTLSServer(h)
			t.Cleanup(s.Close)
			return s
		}
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s
	}
	plain, secure := other(false), other(true)
	var to string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			_, _ = w.Write([]byte(`{"machines": []}`))
			return
		}
		http.Redirect(w, r, to, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs.AddCert(secure.Certificate())
	r := &Reader{HTTP: client, Login: &Login{Service: srv.URL, AccessToken: "secret"}}
	for _, to = range []string{plain.URL + "/", secure.URL + "/", "http://" + srv.Listener.Addr().String() + "/"} {
		if _, err := r.Machines(t.Context(), false); !errors.Is(err, ErrRedirect) {
			t.Errorf("to %s: %v", to, err)
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("%d requests went elsewhere", n)
	}
	to = srv.URL + "/moved"
	if _, err := r.Machines(t.Context(), false); err != nil {
		t.Errorf("on the service: %v", err)
	}
}
