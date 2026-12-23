package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
)

// postEncoded sends a body as a host, with a Content-Encoding, and returns the
// status and the answer.
func (f *fleet) postEncoded(h *testhost.Host, path string, body []byte, encoding string) (int, api.Ack) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.url+path, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.Token.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var ack api.Ack
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
			f.t.Fatal(err)
		}
	}
	return resp.StatusCode, ack
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func jsonOf(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Hosts send their audit trail and logs compressed with gzip, as htc-zygote
// does.
func TestGzipBatches(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	tr := trailOf(t, 5)
	audit := batch(t, tr, 1, 100)
	n := int64(len(audit.Lines))
	if status, ack := f.postEncoded(h, api.AuditPath, gzipped(t, jsonOf(t, audit)), "gzip"); status != 200 || ack.Next != n+1 {
		t.Errorf("audit: %d, next %d, want 200 and %d", status, ack.Next, n+1)
	}
	logs := api.LogBatch{StreamID: "s", Source: "a", First: 1, Lines: []api.LogLine{{Text: "x"}, {Text: "y"}}}
	if status, ack := f.postEncoded(h, api.LogPath, gzipped(t, jsonOf(t, logs)), "GZip"); status != 200 || ack.Next != 3 {
		t.Errorf("logs: %d, next %d, want 200 and 3", status, ack.Next)
	}
	// Uncompressed, as a host does after a 415.
	logs.First, logs.Lines = 3, logs.Lines[:1]
	if status, ack := f.postEncoded(h, api.LogPath, jsonOf(t, logs), ""); status != 200 || ack.Next != 4 {
		t.Errorf("plain logs: %d, next %d, want 200 and 4", status, ack.Next)
	}
	// Uncompressed, the limit is the same as without gzip.
	big := api.LogBatch{StreamID: "s", Source: "a", First: 4, Lines: []api.LogLine{{Text: strings.Repeat("x", api.MaxBatchBytes)}}}
	if status, _ := f.postEncoded(h, api.LogPath, gzipped(t, jsonOf(t, big)), "gzip"); status != http.StatusRequestEntityTooLarge {
		t.Errorf("large once uncompressed: %d, want 413", status)
	}
	if status, _ := f.postEncoded(h, api.LogPath, []byte("not gzip"), "gzip"); status != http.StatusBadRequest {
		t.Errorf("not gzip: %d, want 400", status)
	}
	if status, _ := f.postEncoded(h, api.LogPath, jsonOf(t, logs), "br"); status != http.StatusUnsupportedMediaType {
		t.Errorf("br: %d, want 415", status)
	}
}
