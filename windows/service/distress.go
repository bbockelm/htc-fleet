package service

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// DistressContext is the ML-DSA context of a distress report's signature.
const DistressContext = "htc-fleet distress report v1"

// DistressPath is where on fleetd distress reports go.
const DistressPath = "/api/v1/distress"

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

// DistressReport is what the service tells fleetd when the distribution
// stays down: a report of kind distress, then a report of kind signature
// whose Signature is over the first report's bytes.
func DistressReport(key *mldsa.PrivateKey, m wsl.Machine, problem string, logs []string, now time.Time) ([]byte, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	r := wsl.NewReport("distress").Set("Key", release.FormatPublicKey(key.PublicKey())).
		Set("Time", now.UTC().Format(time.RFC3339)).Set("Nonce", hex.EncodeToString(nonce)).
		Set("Hostname", m.Hostname).Set("Serial", m.Serial).Set("Model", m.Model).
		Set("WindowsBuild", m.WindowsBuild).Set("Problem", problem)
	for _, l := range logs {
		r.Set("Log", l)
	}
	var b bytes.Buffer
	if err := r.Encode(&b); err != nil {
		return nil, err
	}
	sig, err := key.Sign(nil, b.Bytes(), &mldsa.Options{Context: DistressContext})
	if err != nil {
		return nil, err
	}
	if err := wsl.NewReport("signature").Set("Signature", base64.StdEncoding.EncodeToString(sig)).Encode(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// VerifyDistress checks a distress report's signature against the key it
// names, for fleetd, which must still check that the key is one it knows.
func VerifyDistress(body []byte) (*wsl.Report, error) {
	end := bytes.Index(body, []byte("\n-\n"))
	if end < 0 {
		return nil, errors.New("no report")
	}
	signed := body[:end+3]
	dec := wsl.NewDecoder(bytes.NewReader(body))
	r, err := dec.Decode()
	if err != nil {
		return nil, err
	}
	sr, err := dec.Decode()
	if err != nil {
		return nil, err
	}
	if r.Kind != "distress" || sr.Kind != "signature" {
		return nil, fmt.Errorf("reports of kinds %q and %q", r.Kind, sr.Kind)
	}
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than two reports")
	}
	k, _ := r.Get("Key")
	pub, err := release.ParsePublicKey(k)
	if err != nil {
		return nil, err
	}
	v, _ := sr.Get("Signature")
	sig, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, err
	}
	if err := mldsa.Verify(pub, signed, sig, &mldsa.Options{Context: DistressContext}); err != nil {
		return nil, errors.New("the signature does not match")
	}
	return r, nil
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
	body, err := DistressReport(d.Key, d.Machine(), problem, logs, time.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.URL, "/")+DistressPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := d.Client.Do(req)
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
