package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bbockelm/htc-zygote/internal/fleetd/config"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, listen := range []string{addr, ":" + port, "0.0.0.0:" + port, "[::]:" + port} {
		client, url, err := local(&config.Config{Listen: listen, PublicURL: "https://fleet.example.org"})
		if err != nil {
			t.Fatal(err)
		}
		if err := healthcheck(t.Context(), client, url); err != nil {
			t.Errorf("%s: %v", listen, err)
		}
	}
	status = http.StatusServiceUnavailable
	if err := healthcheck(t.Context(), http.DefaultClient, srv.URL); err == nil {
		t.Error("a service that is not well passed")
	}
}

// With a certificate, the check goes to this machine and expects the public
// name.
func TestHealthcheckTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != "example.com" {
			t.Errorf("asked for %s", r.TLS.ServerName)
		}
	}))
	defer srv.Close()
	client, url, err := local(&config.Config{Listen: strings.TrimPrefix(srv.URL, "https://"), PublicURL: "https://example.com", TLSCertFile: "cert"})
	if err != nil {
		t.Fatal(err)
	}
	// The test server's certificate names example.com.
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("not an http.Transport")
	}
	test, _ := srv.Client().Transport.(*http.Transport)
	tr.TLSClientConfig = test.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = ""
	if err := healthcheck(t.Context(), client, url); err != nil {
		t.Error(err)
	}
}
