package server

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// A download waits for its place among those that read logs.
func TestLogDownloadWaits(t *testing.T) { synctest.Test(t, testLogDownloadWaits) }

func testLogDownloadWaits(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	l := testhost.NewLog("agent")
	l.Add(time.Now(), "a line")
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	for range cap(f.srv.reading) {
		f.srv.reading <- struct{}{}
	}
	got := make(chan string, 1)
	go func() {
		_, text := olive.request("GET", webPrefix+"/machines/"+h.Token.HostID+"/logs/download?source=agent", nil)
		got <- text
	}()
	synctest.Wait()
	select {
	case text := <-got:
		t.Fatalf("downloaded while every place was taken: %q", text)
	default:
	}
	<-f.srv.reading
	if text := <-got; !strings.Contains(text, "a line") {
		t.Errorf("%q", text)
	}
	for range cap(f.srv.reading) - 1 {
		<-f.srv.reading
	}
}
