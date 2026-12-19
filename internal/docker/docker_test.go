package docker

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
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
