package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/notify"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

const slackAddr = "127.0.0.1:8003"

// slackHook is a Slack incoming webhook in the test's network.
type slackHook struct {
	mu     sync.Mutex
	posts  []string // the text of each message
	refuse string   // if not empty, the webhook answers 404 with it
}

func (h *slackHook) refusing(word string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refuse = word
}

func (h *slackHook) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.posts...)
}

// withSlack serves a webhook and points the service at it. Unless on, the
// service is not told of the webhook, and only has a way to it.
func withSlack(h *slackHook, on bool) func(*fleet) {
	return func(f *fleet) {
		ln := f.net.listen(slackAddr)
		srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p struct {
				Blocks []struct {
					Text struct{ Text string }
				}
			}
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/services/secret" || json.Unmarshal(body, &p) != nil || len(p.Blocks) != 1 {
				f.t.Errorf("a post to %s: %s", r.URL.Path, body)
				return
			}
			h.mu.Lock()
			h.posts = append(h.posts, p.Blocks[0].Text.Text)
			refuse := h.refuse
			h.mu.Unlock()
			if refuse != "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, refuse)
				return
			}
			_, _ = io.WriteString(w, "ok")
		})}
		go func() { _ = srv.Serve(ln) }()
		f.t.Cleanup(func() { _ = srv.Close() })
		transport := f.net.transport("127.0.0.9", nil)
		f.t.Cleanup(transport.CloseIdleConnections)
		f.opts.notifyTransport = plainHTTP{transport}
		if on {
			file := filepath.Join(f.t.TempDir(), "slack")
			if err := os.WriteFile(file, []byte("https://"+slackAddr+"/services/secret\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			f.cfg.SlackWebhookFile = file
		}
	}
}

// plainHTTP sends the https posts as http, to the webhook in the test's
// network.
type plainHTTP struct{ next http.RoundTripper }

func (p plainHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	return p.next.RoundTrip(out)
}

// settle lets notices of one kind be sent, and the next of the kind be due.
func settle() { pass(notify.Gap) }

func (h *slackHook) want(t *testing.T, n int, words ...string) {
	t.Helper()
	posts := h.got()
	if len(posts) != n {
		t.Fatalf("%d posts, want %d: %q", len(posts), n, posts)
	}
	for _, w := range words {
		if !strings.Contains(posts[n-1], w) {
			t.Errorf("the last post lacks %q: %s", w, posts[n-1])
		}
	}
}

type notifications struct {
	Notifications webNotifications `json:"notifications"`
}

// Each state that needs staff is posted once, when it begins, and not again
// after a restart.
func TestNotifyStaff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, true))
		stan := f.staff()
		var c notifications
		stan.get("/configuration", &c)
		if n := c.Notifications; !n.On || n.SentAt != nil || n.FailedAt != nil {
			t.Errorf("%+v", n)
		}

		// A machine waits for approval.
		h := f.host("box.example.org")
		otto := f.signIn("Otto <@here>")
		id := otto.claim(h)
		settle()
		slack.want(t, 1, "A machine is waiting for approval", "<"+f.url+"/machines/"+id+"|box.example.org>",
			"added by Otto &lt;@here&gt;", "<"+f.url+"/approvals|Open Approvals>")
		must(t, h.Poll(t.Context()))
		stan.get("/configuration", &c)
		if n := c.Notifications; !n.On || n.SentAt == nil || n.FailedAt != nil {
			t.Errorf("%+v", n)
		}

		// A burst of them is one message.
		for _, name := range []string{"a", "b", "c"} {
			otto.claim(f.host(name))
		}
		settle()
		slack.want(t, 2, "3 machines are waiting for approval")

		// A commit is refused, once.
		f.commit(map[string]any{"profiles/zzz.json": profile{"release": "r/404"}})
		f.srv.Sync(t.Context())
		f.srv.Sync(t.Context())
		settle()
		slack.want(t, 3, "A commit to the fleet repository was refused", "zzz.json", "<"+f.url+"/configuration|")

		// Neither is posted again after a restart.
		f.stop()
		f.start()
		settle()
		slack.want(t, 3)

		// A team that staff must make visible.
		olive := f.owner()
		team := olive.createTeam("Olive's & co")
		stan.createTeam("Staff's own")
		settle()
		slack.want(t, 4, "A new team is waiting to be made visible", "<"+f.url+"/teams/"+team+"|Olive's &amp; co>", "created by olive")
	})
}

// A Windows PC's problem is posted when it begins, not with each report.
func TestNotifyDistress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, true))
		f.withWindows()
		owner := f.owner()
		pc, key := f.windowsPC()
		f.accept(owner, pc)
		id := pc.Token.HostID
		must(t, f.follows(pc))
		settle()
		slack.want(t, 0)

		problem := func(text string) {
			t.Helper()
			if code, body := f.distress(key, time.Now(), text); code != http.StatusNoContent {
				t.Fatalf("%d %s", code, body)
			}
		}
		problem("WSL did not start <!channel>")
		settle()
		slack.want(t, 1, "A Windows PC reported a problem", "<"+f.url+"/machines/"+id+"|pc>",
			"WSL did not start &lt;!channel&gt; (owned by olive)", "<"+f.url+"/fleet|Open Fleet>")
		for range 3 {
			pass(6 * time.Hour)
			problem("still down")
		}
		settle()
		slack.want(t, 1)

		// Back, and then down again.
		must(t, pc.Login(t.Context()))
		must(t, f.follows(pc))
		pass(time.Hour)
		problem("down again")
		settle()
		slack.want(t, 2, "down again")
	})
}

// An update that stops is posted once.
func TestNotifyUpdateStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withUpdate, withSlack(slack, true))
		g := f.group(6)
		g.pass(13 * time.Hour)
		offered := g.offered()
		if len(offered) < 3 {
			t.Fatalf("offered %d", len(offered))
		}
		for _, h := range offered[:3] {
			f.report(h, api.SelfUpdateOn, "v1", "no space")
		}
		if n := len(g.offered()); n != 0 {
			t.Fatalf("%d are still offered it", n)
		}
		g.pass(notify.Gap)
		g.pass(notify.Gap)
		slack.want(t, 1, "An update of htc-zygote was stopped", "Version v2: 3 machines could not install it: m0",
			"<"+f.url+"/configuration#updates|Open Configuration>")
	})
}

// Without the setting, nothing is posted, and the page says so.
func TestNotifyOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, false))
		f.signIn("otto").claim(f.host("one"))
		f.commit(map[string]any{"profiles/zzz.json": profile{"release": "r/404"}})
		f.srv.Sync(t.Context())
		settle()
		slack.want(t, 0)
		var c notifications
		stan := f.staff()
		stan.get("/configuration", &c)
		if n := c.Notifications; n.On || n.SentAt != nil || n.FailedAt != nil {
			t.Errorf("%+v", n)
		}
		if text := stan.expect(409, "POST", "/notifications/test", map[string]any{}, nil); !strings.Contains(text, "not_configured") {
			t.Error(text)
		}
		slack.want(t, 0)
	})
}

// Staff can have a test message sent at once, and not many in a row.
func TestNotifyTestMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, true))
		olive := f.owner()
		sue := f.signIn("Sue <!here>", "staff")
		const path = "/notifications/test"

		// Not by others, nor with a token.
		if text := olive.expect(403, "POST", path, map[string]any{}, nil); !strings.Contains(text, "staff_only") {
			t.Error(text)
		}
		if got := f.statusAsHost("POST", webPrefix+path, f.reader(sue).Login.AccessToken); got != 401 {
			t.Errorf("with a person's token: %d", got)
		}
		slack.want(t, 0)

		// While a machine's notice waits for the window.
		f.signIn("otto").claim(f.host("box"))
		var res webTestResult
		sue.expect(200, "POST", path, map[string]any{}, &res)
		if !res.Sent || res.Problem != "" {
			t.Errorf("%+v", res)
		}
		slack.want(t, 1, "*A test message*", "Sent by Sue &lt;!here&gt; from "+strings.TrimPrefix(f.url, "http://")+" to check that messages reach this channel.",
			"<"+f.url+"/configuration|Open Configuration>")
		var c notifications
		sue.get("/configuration", &c)
		if n := c.Notifications; n.SentAt == nil || n.FailedAt != nil {
			t.Errorf("%+v", n)
		}

		// Not again at once.
		if text := sue.expect(429, "POST", path, map[string]any{}, nil); !strings.Contains(text, "too_soon") {
			t.Error(text)
		}
		settle()
		slack.want(t, 2, "A machine is waiting for approval")

		// Slack refuses.
		slack.refusing("no_service")
		sue.expect(200, "POST", path, map[string]any{}, &res)
		if res.Sent || res.Problem != "Slack refused the message: 404 no_service." {
			t.Errorf("%+v", res)
		}
		sue.get("/configuration", &c)
		if n := c.Notifications; n.FailedAt == nil || n.Problem == "" {
			t.Errorf("%+v", n)
		}

		log := f.audit(store.AuditFilter{Events: []string{store.NotificationTested.Name, store.NotificationTestFailed.Name}, Sort: "at", Ascending: true})
		if len(log) != 2 {
			t.Fatalf("%+v", log)
		}
		for i, want := range []struct{ event, outcome, detail string }{
			{store.NotificationTested.Name, store.Success, "Slack took it."},
			{store.NotificationTestFailed.Name, store.Failure, "Slack refused the message: 404 no_service."},
		} {
			e := log[i]
			if e.Event != want.event || e.Outcome != want.outcome || e.Detail != want.detail || e.Actor.Name != "Sue <!here>" || e.Actor.Principal != sue.who.Principal {
				t.Errorf("%d: %+v", i, e)
			}
		}
	})
}

// A webhook that does not answer delays no request, and its address is not
// logged.
func TestNotifySlackDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &lockedBuffer{}
		f := newFleet(t, func(f *fleet) {
			f.opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
			file := filepath.Join(f.t.TempDir(), "slack")
			// Nobody listens there.
			if err := os.WriteFile(file, []byte("https://127.0.0.1:8099/services/secret\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			f.cfg.SlackWebhookFile = file
			transport := f.net.transport("127.0.0.9", nil)
			f.t.Cleanup(transport.CloseIdleConnections)
			f.opts.notifyTransport = plainHTTP{transport}
		})
		f.signIn("otto").claim(f.host("one"))
		pass(notify.GiveUp + notify.Gap)
		var c notifications
		f.staff().get("/configuration", &c)
		if n := c.Notifications; !n.On || n.FailedAt == nil || n.Problem == "" || strings.Contains(n.Problem, "secret") {
			t.Errorf("%+v", n)
		}
		if l := logs.String(); !strings.Contains(l, "not sent") || strings.Contains(l, "services/secret") {
			t.Errorf("%s", l)
		}
	})
}

// A journal that was cut short or replaced is posted once.
func TestNotifyJournalCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, true))
		f.owner()
		f.stop()
		if err := os.RemoveAll(filepath.Dir(journalPath(f.cfg.DataDir))); err != nil {
			t.Fatal(err)
		}
		f.start()
		settle()
		slack.want(t, 1, "The audit journal was cut short or replaced", "It was cut short or replaced.", "<"+f.url+"/audit|Open Audit log>")
		f.stop()
		f.start()
		settle()
		slack.want(t, 1)
	})
}

// A machine's broken trail is posted, and not again within a day, also after
// a restart.
func TestNotifyTrailBroken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slack := &slackHook{}
		f := newFleet(t, withSlack(slack, true))
		olive := f.owner()
		h := f.joined(olive, "one <!channel>")
		tr := trailOf(t, 4)
		ctx := t.Context()
		first := batch(t, tr, 1, 10)
		if _, err := h.SendAudit(ctx, first); err != nil {
			t.Fatal(err)
		}
		settle()
		slack.want(t, 0)
		// Records go missing and one is changed: the service asks for the
		// missing ones once, and then takes what comes after.
		next := first.First + int64(len(first.Lines))
		changed := func() {
			t.Helper()
			for i := range 3 {
				tr.Record("zygote.later", "agent", fmt.Sprint(i), "success", nil)
			}
			rest := batch(t, tr, next, 100)
			gap := api.AuditBatch{StreamID: rest.StreamID, First: rest.First + 1, Lines: slices.Clone(rest.Lines[1:])}
			gap.Lines[0] = strings.Replace(gap.Lines[0], "agent", "nobody", 1)
			must(t, h.Login(ctx))
			for range 2 {
				if _, err := h.SendAudit(ctx, gap); err != nil {
					t.Fatal(err)
				}
			}
			next = rest.First + int64(len(rest.Lines))
		}
		changed()
		settle()
		slack.want(t, 1, "A machine's audit trail is broken", "<"+f.url+"/machines/"+h.Token.HostID+"|one &lt;!channel&gt;>",
			"1 problem (owned by olive)", "<"+f.url+"/audit|Open Audit log>")
		changed()
		f.stop()
		f.start()
		changed()
		settle()
		slack.want(t, 1)
		pass(trailBrokenQuiet)
		changed()
		settle()
		slack.want(t, 2, "A machine's audit trail is broken")
		if n := len(f.audit(store.AuditFilter{Events: []string{"fleet.trail.broken"}})); n != 4 {
			t.Errorf("%d breaks in the audit log", n)
		}
	})
}
