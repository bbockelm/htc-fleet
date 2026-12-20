package server

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/distress"
)

// A machine that staff registered by its key says what it is in its first
// report.
func TestWindowsRegistered(t *testing.T) {
	f := newFleet(t)
	f.withWindows()
	staff := f.staff()
	h := f.newHost("pc")
	var out struct {
		ID string `json:"machine_id"`
	}
	staff.expect(200, "POST", "/keys", map[string]any{"public_key": release.FormatPublicKey(h.Public()), "label": "pc", "profile": "default"}, &out)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, key := newKey(t)
	h.Machine.Host, h.Machine.ReportingKey = release.HostWSL, release.FormatPublicKey(key.PublicKey())
	if err := f.follows(h); err != nil {
		t.Fatal(err)
	}
	if m := staff.machine(out.ID); m.State.Key != "attention" || m.Machine.Host != release.HostWSL {
		t.Errorf("%+v", m.State)
	}
	if status, text := f.distress(key, time.Now(), "down"); status != http.StatusNoContent {
		t.Errorf("a report: %d %s", status, text)
	}
}

// distress sends a report as the Windows side does.
func (f *fleet) distress(key *mldsa.PrivateKey, at time.Time, problem string) (int, string) {
	f.t.Helper()
	body, err := distress.New(key, distress.Report{Time: at, Problem: problem})
	if err != nil {
		f.t.Fatal(err)
	}
	return f.postDistress(body)
}

func (f *fleet) postDistress(body []byte) (int, string) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(context.WithoutCancel(f.t.Context()), http.MethodPost, f.url+api.DistressPath, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, string(text)
}

func TestDistress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.withWindows()
		owner, staff := f.owner(), f.staff()
		pc, key := f.windowsPC()
		want := func(what string, status int, gotStatus int, text string) {
			t.Helper()
			if gotStatus != status {
				t.Errorf("%s: %d %s, want %d", what, gotStatus, text, status)
			}
		}
		code, text := f.distress(key, time.Now(), "down")
		want("before it is accepted", http.StatusForbidden, code, text)
		f.accept(owner, pc)
		id := pc.Token.HostID
		if err := f.follows(pc); err != nil {
			t.Fatal(err)
		}
		for _, page := range []string{owner.expect(200, "GET", "/machines/"+id, nil, nil), staff.expect(200, "GET", "/fleet", nil, nil)} {
			if strings.Contains(page, pc.Machine.ReportingKey) {
				t.Error("the key is shown")
			}
		}

		time.Sleep(15 * time.Minute)
		first, err := distress.New(key, distress.Report{Time: time.Now(), Problem: "the distribution has\u202e not run", Log: []string{"one", "two"}})
		if err != nil {
			t.Fatal(err)
		}
		code, text = f.postDistress(bytes.Replace(first, []byte("not run"), []byte("now run"), 1))
		want("a changed report", http.StatusForbidden, code, text)
		code, text = f.postDistress(first)
		want("the first", http.StatusNoContent, code, text)
		for _, who := range []*browser{owner, staff} {
			m := who.machine(id)
			if len(m.Distress) != 1 || m.Distress[0].Problem != "the distribution has not run" || !slices.Equal(m.Distress[0].Log, []string{"one", "two"}) {
				t.Errorf("the page has %+v", m.Distress)
			}
			if m.State.Key != "distress" || m.State.Tone != "bad" || !strings.Contains(m.State.Text, "has not run") {
				t.Errorf("state %+v", m.State)
			}
			if !slices.ContainsFunc(m.Events, func(e webEvent) bool { return strings.Contains(e.Text, "has not run") }) {
				t.Errorf("events %+v", m.Events)
			}
		}

		// No report counts twice, and there are few of them.
		code, text = f.postDistress(first)
		want("the first again", http.StatusConflict, code, text)
		code, text = f.distress(key, time.Now().Add(time.Minute), "down")
		want("one soon after", http.StatusTooManyRequests, code, text)
		time.Sleep(2 * time.Hour)
		code, text = f.postDistress(first)
		want("the first later", http.StatusConflict, code, text)
		code, text = f.distress(key, time.Now().Add(2*time.Hour), "down")
		want("one from the future", http.StatusConflict, code, text)
		for range 12 {
			code, text = f.distress(key, time.Now(), "still down")
			want("one later", http.StatusNoContent, code, text)
			time.Sleep(6 * time.Hour)
		}
		owner = f.owner() // the first session ended meanwhile
		if n := len(owner.machine(id).Distress); n != 10 {
			t.Errorf("%d reports are kept", n)
		}

		// The key opens nothing else, and only the key of this machine counts.
		_, other := newKey(t)
		code, text = f.distress(other, time.Now(), "down")
		want("another key", http.StatusForbidden, code, text)
		pc.Machine.ReportingKey = release.FormatPublicKey(other.PublicKey())
		if err := pc.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := f.follows(pc); err != nil {
			t.Fatal(err)
		}
		if m := owner.machine(id); m.State.Key == "distress" {
			t.Error("the machine is back, and its state does not show it")
		}
		code, text = f.distress(other, time.Now(), "down")
		want("a key given later", http.StatusForbidden, code, text)
		code, text = f.distress(key, time.Now(), "down")
		want("the key from the enrollment", http.StatusNoContent, code, text)

		owner.post("/machines/"+id+"/revoke", map[string]any{})
		time.Sleep(6 * time.Hour)
		code, text = f.distress(key, time.Now(), "down")
		want("a revoked machine", http.StatusForbidden, code, text)

		code, text = f.postDistress([]byte("Kind = distress\n"))
		want("no report", http.StatusBadRequest, code, text)
		code, text = f.postDistress(bytes.Repeat([]byte("x"), distress.MaxBody+1))
		want("a large one", http.StatusRequestEntityTooLarge, code, text)
		for range 40 {
			code, text = f.postDistress(nil)
		}
		want("many", http.StatusTooManyRequests, code, text)
	})
}

// An enrollment replaces the key, and a PC that comes back as another machine
// takes its key along.
func TestReportingKeyEnrolledAgain(t *testing.T) {
	f := newFleet(t)
	owner := f.owner()
	pc, key := f.windowsPC()
	f.accept(owner, pc)
	by := func(key *mldsa.PrivateKey) string {
		h, err := f.srv.store.HostByReportingKey(t.Context(), key.PublicKey())
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			return ""
		}
		return h.ID
	}
	if by(key) != pc.Token.HostID {
		t.Error("the key is not bound")
	}
	_, next := newKey(t)
	pc.Machine.ReportingKey = release.FormatPublicKey(next.PublicKey())
	if err := pc.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if by(key) != "" || by(next) != pc.Token.HostID {
		t.Error("the key of the second enrollment is not the one bound")
	}
	again := f.newHost("pc")
	again.Machine = pc.Machine
	if err := again.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.accept(owner, again)
	if by(next) != again.Token.HostID {
		t.Error("the key is still the first machine's")
	}
}
