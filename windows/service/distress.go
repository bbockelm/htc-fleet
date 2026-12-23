package service

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/windows/distress"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// ReportingKey reads the Windows side's reporting key, making it the first
// time. The key signs distress reports and nothing else; the link passes its
// public half to htc-zygote, which gives it to fleetd.
func ReportingKey(path string) (*mldsa.PrivateKey, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the service's own file
	if errors.Is(err, fs.ErrNotExist) {
		key, err := release.GenerateKey()
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		data = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not a PEM file", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA87() {
		return nil, fmt.Errorf("%s is not an ML-DSA-87 key", path)
	}
	return key, nil
}

// clientFor is client, trusting the certificate authorities of the
// settings' AUTH_SSL_CLIENT_CAFILE besides Windows'.
func clientFor(client *http.Client, s *wsl.Settings) (*http.Client, error) {
	roots, err := s.Roots()
	if err != nil || roots == nil {
		return client, err
	}
	base, ok := client.Transport.(*http.Transport)
	if client.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		return nil, errors.New("the client's transport cannot take certificate authorities")
	}
	t := base.Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	c := *client
	c.Transport = t
	return &c, nil
}

// Distresser sends distress reports.
type Distresser struct {
	Key     *mldsa.PrivateKey
	Machine func() wsl.Machine
	Logs    func() []string // the end of the log, sent along
	Client  *http.Client
}

// Send posts a distress report to fleetd.
func (d *Distresser) Send(ctx context.Context, s *wsl.Settings, problem string) error {
	if s.URL == "" {
		return errors.New("FLEETD_URL is not set")
	}
	var logs []string
	if d.Logs != nil {
		logs = d.Logs()
	}
	body, err := distress.New(d.Key, distress.Report{Time: time.Now(), Machine: d.Machine(), Problem: problem, Log: logs})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.URL, "/")+api.DistressPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	client, err := clientFor(d.Client, s)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("fleetd answered %s", resp.Status)
	}
	return nil
}
