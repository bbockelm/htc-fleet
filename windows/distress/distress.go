// Package distress is the report that the htc-wsl service sends to
// htc-fleetd by itself, when its distribution stays down and htc-zygote
// cannot report. The reporting key signs it, which signs nothing else and
// gives access to nothing.
package distress

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// Context is the ML-DSA context of a report's signature.
const Context = "htc-fleet distress report v1"

// What a report holds at most. New cuts what is longer, and keeps the last
// lines of the log.
const (
	MaxBody    = 64 << 10
	MaxProblem = 2000 // bytes
	MaxLine    = 300  // bytes
	MaxLines   = 100
	maxField   = 200
)

// Kinds of the two reports in a body.
const (
	kindDistress  = "distress"
	kindSignature = "signature"
)

// Report is what the service says.
type Report struct {
	Key     *mldsa.PublicKey
	Time    time.Time // by the PC's clock
	Machine wsl.Machine
	Problem string
	Log     []string // the end of its log
}

// New makes a signed report: a report of kind distress, then one of kind
// signature, whose Signature is over the first one's bytes.
func New(key *mldsa.PrivateKey, r Report) ([]byte, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	m := r.Machine
	w := wsl.NewReport(kindDistress).Set("Key", release.FormatPublicKey(key.PublicKey())).
		Set("Time", r.Time.UTC().Format(time.RFC3339Nano)).Set("Nonce", hex.EncodeToString(nonce)).
		Set("Hostname", cut(m.Hostname, maxField)).Set("Serial", cut(m.Serial, maxField)).
		Set("Manufacturer", cut(m.Manufacturer, maxField)).Set("Model", cut(m.Model, maxField)).
		Set("WindowsBuild", cut(m.WindowsBuild, maxField)).Set("Problem", cut(r.Problem, MaxProblem))
	for _, l := range r.Log[max(0, len(r.Log)-MaxLines):] {
		w.Set("Log", cut(l, MaxLine))
	}
	var b bytes.Buffer
	if err := w.Encode(&b); err != nil {
		return nil, err
	}
	sig, err := key.Sign(nil, b.Bytes(), &mldsa.Options{Context: Context})
	if err != nil {
		return nil, err
	}
	if err := wsl.NewReport(kindSignature).Set("Signature", base64.StdEncoding.EncodeToString(sig)).Encode(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// cut shortens s to n bytes, between characters.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Parse reads a report. Its signature is unchecked until Verify of what it
// returns says otherwise.
func Parse(body []byte) (*Unverified, error) {
	if len(body) > MaxBody {
		return nil, errors.New("the report is too large")
	}
	end := bytes.Index(body, []byte("\n-\n"))
	if end < 0 {
		return nil, errors.New("no report")
	}
	u := &Unverified{signed: body[:end+3]}
	dec := wsl.NewDecoder(bytes.NewReader(body))
	first, err := dec.Decode()
	if err != nil {
		return nil, err
	}
	second, err := dec.Decode()
	if err != nil {
		return nil, err
	}
	if first.Kind != kindDistress || second.Kind != kindSignature {
		return nil, fmt.Errorf("reports of kinds %q and %q", first.Kind, second.Kind)
	}
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than two reports")
	}
	get := func(name string) string { v, _ := first.Get(name); return v }
	r := &u.report
	if r.Key, err = release.ParsePublicKey(get("Key")); err != nil {
		return nil, err
	}
	if r.Time, err = time.Parse(time.RFC3339Nano, get("Time")); err != nil {
		return nil, err
	}
	r.Machine = wsl.Machine{Manufacturer: get("Manufacturer"), Model: get("Model"), Serial: get("Serial"),
		Hostname: get("Hostname"), WindowsBuild: get("WindowsBuild")}
	r.Problem = get("Problem")
	if r.Log = first.All("Log"); len(r.Log) > MaxLines {
		return nil, errors.New("too many lines of the log")
	}
	v, _ := second.Get("Signature")
	if u.signature, err = base64.StdEncoding.DecodeString(v); err != nil {
		return nil, err
	}
	return u, nil
}

// Unverified is a report whose signature has not been checked.
type Unverified struct {
	report            Report
	signed, signature []byte
}

// Key is the key that the report says signed it.
func (u *Unverified) Key() *mldsa.PublicKey { return u.report.Key }

// Verify checks the signature and returns the report. Whose key it is, is for
// the caller to know.
func (u *Unverified) Verify() (*Report, error) {
	if err := mldsa.Verify(u.report.Key, u.signed, u.signature, &mldsa.Options{Context: Context}); err != nil {
		return nil, errors.New("the signature does not match")
	}
	return &u.report, nil
}
