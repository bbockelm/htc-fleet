package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadLines(t *testing.T) {
	var in bytes.Buffer
	at := time.Date(2026, 12, 16, 1, 2, 3, 4, time.UTC)
	frame := func(stream byte, text string) {
		at = at.Add(time.Second)
		data := at.Format("2006-01-02T15:04:05.000000000Z07:00") + " " + text
		header := [8]byte{stream}
		binary.BigEndian.PutUint32(header[4:], uint32(len(data))) //nolint:gosec // small
		in.Write(header[:])
		in.WriteString(data)
	}
	frame(1, "one\n")
	frame(1, "two ")
	frame(2, "error\r\n")
	frame(1, "and a half\n")
	frame(1, "\n")
	for range 5 {
		frame(2, strings.Repeat("x", 16<<10))
	}
	frame(2, "\n")
	frame(1, "no end")
	var got []string
	if err := readLines(&in, func(l LogLine) {
		got = append(got, fmt.Sprintf("%d %d %.12s", l.Time.Second(), len(l.Text), l.Text))
	}); err != nil {
		t.Fatal(err)
	}
	want := "4 3 one|6 5 error|5 14 two and a ha|8 0 |9 65536 xxxxxxxxxxxx|15 6 no end"
	if strings.Join(got, "|") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(got, "|"), want)
	}
	for _, bad := range []string{"HTTP/1.1 200 OK", "\x01\x00\x00\x00\x00\x00\x00\x04what", "\x01\x00"} {
		if err := readLines(strings.NewReader(bad), func(LogLine) {}); err == nil {
			t.Errorf("no error for %q", bad)
		}
	}
}

// Demultiplex into a Limited keeps only the beginning: io.Copy must not get
// around Write.
func TestLimited(t *testing.T) {
	var stream bytes.Buffer
	for range 3 {
		stream.Write([]byte{1, 0, 0, 0, 0, 0, 0x10, 0})
		stream.Write(bytes.Repeat([]byte("x"), 0x1000))
	}
	out := &Limited{Left: MaxExecOutput}
	if err := Demultiplex(out, &stream); err != nil || len(out.String()) != MaxExecOutput {
		t.Errorf("%d bytes, %v", len(out.String()), err)
	}
}

// With CutOutput, Exec stops reading endless output, waits for the command to
// end, and fails.
func TestExecCutsOutput(t *testing.T) {
	dir, err := os.MkdirTemp("", "dock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socket := filepath.Join(dir, "s")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var inspected atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /"+apiVersion+"/containers/c/exec", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Id": "e"}`)
	})
	mux.HandleFunc("POST /"+apiVersion+"/exec/e/start", func(w http.ResponseWriter, r *http.Request) {
		frame := append([]byte{1, 0, 0, 0, 0, 0, 4, 0}, bytes.Repeat([]byte("y\n"), 512)...)
		for r.Context().Err() == nil {
			if _, err := w.Write(frame); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /"+apiVersion+"/exec/e/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Running": %v, "ExitCode": 0}`, inspected.Add(1) < 2)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, out, err := New(socket).Exec(CutOutput(ctx), "c", []string{"yes"})
	if !errors.Is(err, ErrLongOutput) || len(out) != MaxExecOutput || inspected.Load() != 2 || ctx.Err() != nil {
		t.Errorf("%d bytes, %v, inspected %d times", len(out), err, inspected.Load())
	}
}
