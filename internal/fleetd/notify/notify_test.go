package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// secretPath is in the webhook's address, and must never be logged.
const secretPath = "/services/T000/B000/secretpart"

// pipeListener is a network in memory, which a synctest bubble can wait on.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "tcp" }
func (pipeAddr) String() string  { return "127.0.0.1:443" }

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	ours, theirs := net.Pipe()
	select {
	case l.conns <- theirs:
		return ours, nil
	case <-l.done:
		return nil, errors.New("connection refused")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type attempt struct {
	at   time.Time
	body slackPayload
}

// hook is a Slack webhook and a notifier that posts to it.
type hook struct {
	t      *testing.T
	n      *Notifier
	logs   *lockedBuffer
	mu     sync.Mutex
	tries  []attempt
	answer func(i int, w http.ResponseWriter, r *http.Request)
}

// newHook serves the webhook and runs a notifier, in a bubble. answer
// writes the answer to the i'th post; nil answers ok.
func newHook(t *testing.T, answer func(i int, w http.ResponseWriter, r *http.Request)) *hook {
	t.Helper()
	h := &hook{t: t, logs: &lockedBuffer{}, answer: answer}
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p slackPayload
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != secretPath || r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(body, &p) != nil {
			t.Errorf("a post to %s, %s: %s", r.URL.Path, r.Header.Get("Content-Type"), body)
		}
		h.mu.Lock()
		i := len(h.tries)
		h.tries = append(h.tries, attempt{time.Now(), p})
		h.mu.Unlock()
		if h.answer != nil {
			h.answer(i, w, r)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	srv.Listener = ln
	srv.Start()
	sink := NewSlack(func() (string, error) { return "https://hooks.slack.test" + secretPath, nil })
	transport := &http.Transport{DialContext: ln.dial, DialTLSContext: ln.dial}
	sink.Client.Transport = rewrite{transport}
	h.n = New(sink, "https://fleet.example.org", slog.New(slog.NewTextHandler(h.logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.n.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		srv.Close()
		transport.CloseIdleConnections()
		if strings.Contains(h.logs.String(), "secretpart") {
			t.Errorf("the log has the webhook's address:\n%s", h.logs)
		}
	})
	return h
}

// rewrite sends https requests as http, to the server in memory.
type rewrite struct{ next http.RoundTripper }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	return r.next.RoundTrip(out)
}

func (h *hook) attempts() []attempt {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]attempt(nil), h.tries...)
}

// pass lets time go by, and what it set off finish.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func text(a attempt) string {
	if len(a.body.Blocks) != 1 {
		return ""
	}
	return a.body.Blocks[0].Text.Text
}

func machine(name string) Notice {
	return Notice{Kind: MachineWaiting, Name: name, Detail: "added by Olive"}
}

// A burst of notices of one kind is one message, which lists the first.
func TestCoalesce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, nil)
		for i := range 30 {
			h.n.Notify(machine("pc-" + string(rune('a'+i%26))))
		}
		h.n.Notify(Notice{Kind: CommitRefused, Name: "abc123", Detail: "bad signature"})
		pass(Window - time.Second)
		if n := len(h.attempts()); n != 0 {
			t.Fatalf("%d posts before the window ends", n)
		}
		pass(2 * time.Second)
		tries := h.attempts()
		if len(tries) != 2 {
			t.Fatalf("%d posts, want one for each kind", len(tries))
		}
		got := text(tries[0])
		if tries[0].body.Text != "30 machines are waiting for approval" || strings.Count(got, "• ") != MaxListed ||
			!strings.Contains(got, "and 20 more") || !strings.Contains(got, "<https://fleet.example.org/approvals|Open Approvals>") {
			t.Errorf("%q\n%s", tries[0].body.Text, got)
		}
		if !strings.Contains(text(tries[1]), "abc123: bad signature") || !strings.Contains(text(tries[1]), "/configuration|") {
			t.Errorf("%s", text(tries[1]))
		}
		if s := h.n.Status(); !s.On || !s.OK() || s.SentAt.IsZero() || !s.FailedAt.IsZero() {
			t.Errorf("%+v", s)
		}
	})
}

// Messages of one kind are at least Gap apart; those of other kinds are not
// held back by them.
func TestGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, nil)
		h.n.Notify(machine("one"))
		pass(Window)
		h.n.Notify(machine("two"))
		h.n.Notify(machine("three"))
		h.n.Notify(Notice{Kind: Distress, Name: "pc", Link: "https://fleet.example.org/machines/h-1", Detail: "down"})
		pass(Window)
		tries := h.attempts()
		if len(tries) != 2 || !strings.Contains(text(tries[1]), "<https://fleet.example.org/machines/h-1|pc>: down") {
			t.Fatalf("%+v", tries)
		}
		pass(Gap - Window - time.Second)
		if n := len(h.attempts()); n != 2 {
			t.Fatalf("%d posts within the gap", n)
		}
		pass(2 * time.Second)
		tries = h.attempts()
		if len(tries) != 3 || tries[2].body.Text != "2 machines are waiting for approval" || tries[2].at.Sub(tries[0].at) < Gap {
			t.Fatalf("%+v", tries)
		}
	})
}

// A post that Slack refuses for now is sent again, not before Retry-After.
func TestRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, func(i int, w http.ResponseWriter, _ *http.Request) {
			switch i {
			case 0:
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
			default:
				_, _ = io.WriteString(w, "ok")
			}
		})
		h.n.Notify(machine("one"))
		pass(time.Hour)
		tries := h.attempts()
		if len(tries) != 3 {
			t.Fatalf("%d posts", len(tries))
		}
		if d := tries[1].at.Sub(tries[0].at); d < 120*time.Second {
			t.Errorf("sent again after %v", d)
		}
		if d := tries[2].at.Sub(tries[1].at); d < firstBackoff {
			t.Errorf("sent again after %v", d)
		}
		if s := h.n.Status(); !s.OK() || s.Problem != "" {
			t.Errorf("%+v", s)
		}
		if strings.Contains(h.logs.String(), "not sent") {
			t.Errorf("logged: %s", h.logs)
		}
	})
}

// A message that cannot be sent is given up after GiveUp, and logged once.
func TestGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		h.n.Notify(machine("one"))
		pass(GiveUp)
		pass(time.Hour)
		tries := h.attempts()
		if len(tries) < 3 || tries[len(tries)-1].at.Sub(tries[0].at) > GiveUp {
			t.Errorf("%d posts, the last after %v", len(tries), tries[len(tries)-1].at.Sub(tries[0].at))
		}
		if n := strings.Count(h.logs.String(), "not sent"); n != 1 {
			t.Errorf("logged %d times:\n%s", n, h.logs)
		}
		if s := h.n.Status(); s.OK() || s.Problem != "the webhook answered 503" {
			t.Errorf("%+v", s)
		}
		// The next one is tried afresh.
		h.answer = nil
		h.n.Notify(machine("two"))
		pass(Gap)
		if s := h.n.Status(); !s.OK() || s.FailedAt.IsZero() || s.Problem == "" {
			t.Errorf("%+v", s)
		}
	})
}

// A refusal that will not pass is not tried again, and Slack's word for it
// is shown.
func TestRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "no_service")
		})
		h.n.Notify(machine("one"))
		pass(time.Hour)
		if n := len(h.attempts()); n != 1 {
			t.Errorf("%d posts", n)
		}
		if s := h.n.Status(); s.OK() || s.Problem != "the webhook answered 404 no_service" {
			t.Errorf("%+v", s)
		}
	})
}

// Notices are taken while Slack does not answer, and each post ends.
func TestSlackHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		h := newHook(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(release) })
		for range 1000 {
			h.n.Notify(machine("one"))
			h.n.Notify(Notice{Kind: TeamWaiting, Name: "team"})
		}
		pass(GiveUp + time.Hour)
		tries := h.attempts()
		if len(tries) < 4 {
			t.Errorf("%d posts", len(tries))
		}
		for i := 1; i < len(tries); i++ {
			if d := tries[i].at.Sub(tries[i-1].at); d < SlackTimeout {
				t.Errorf("post %d after %v", i, d)
			}
		}
		if s := h.n.Status(); s.OK() || !strings.Contains(s.Problem, "could not reach Slack") {
			t.Errorf("%+v", s)
		}
		if n := strings.Count(h.logs.String(), "not sent"); n != 2 {
			t.Errorf("logged %d times:\n%s", n, h.logs)
		}
	})
}

// An address where nobody answers is not logged.
func TestUnreachable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &lockedBuffer{}
		sink := NewSlack(func() (string, error) { return "https://127.0.0.1:1" + secretPath, nil })
		sink.Client.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}}
		n := New(sink, "https://fleet.example.org", slog.New(slog.NewTextHandler(logs, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			n.Run(ctx)
			close(done)
		}()
		n.Notify(machine("one"))
		pass(GiveUp + time.Hour)
		cancel()
		<-done
		s := n.Status()
		if s.OK() || !strings.Contains(s.Problem, "connection refused") || strings.Contains(s.Problem, "secretpart") {
			t.Errorf("%+v", s)
		}
		if !strings.Contains(logs.String(), "not sent") || strings.Contains(logs.String(), "secretpart") {
			t.Errorf("%s", logs)
		}
	})
}

// A file that does not hold an address is a problem that names neither.
func TestBadAddress(t *testing.T) {
	sink := NewSlack(func() (string, error) { return "not an address " + secretPath, nil })
	err := sink.Send(t.Context(), &Message{Kind: MachineWaiting, Page: "https://fleet.example.org/approvals"})
	if err == nil || strings.Contains(err.Error(), "secretpart") {
		t.Errorf("%v", err)
	}
	if CheckURL("https://hooks.slack.com/services/x") != nil || CheckURL("ftp://x") == nil || CheckURL("/x") == nil {
		t.Error("CheckURL")
	}
	// Plain http would carry the address in the clear.
	sink = NewSlack(func() (string, error) { return "http://hooks.slack.test" + secretPath, nil })
	sink.Client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("an http address was posted to")
		return nil, errors.New("no")
	})
	err = sink.Send(t.Context(), &Message{Kind: MachineWaiting, Page: "https://fleet.example.org/approvals"})
	if err == nil || strings.Contains(err.Error(), "secretpart") || strings.Contains(err.Error(), "hooks.slack.test") {
		t.Errorf("%v", err)
	}
	if err := CheckURL("http://hooks.slack.test" + secretPath); err == nil || strings.Contains(err.Error(), "secretpart") {
		t.Errorf("%v", err)
	}
}

// A test message is sent at once, past the window and the gap of others, and
// counts as a message.
func TestTestMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, nil)
		h.n.Notify(machine("one"))
		pass(Window)
		h.n.Notify(machine("two")) // waits for the gap
		if err := h.n.Test(t.Context(), "Sent by Stan <!channel>."); err != nil {
			t.Fatal(err)
		}
		tries := h.attempts()
		if len(tries) != 2 {
			t.Fatalf("%d posts", len(tries))
		}
		if got, want := text(tries[1]), "*A test message*\n• Sent by Stan &lt;!channel&gt;.\n<https://fleet.example.org/configuration|Open Configuration>"; got != want {
			t.Errorf("%q, want %q", got, want)
		}
		if s := h.n.Status(); !s.OK() || !s.SentAt.Equal(time.Now()) {
			t.Errorf("%+v", s)
		}
		// Not again within TestInterval.
		pass(TestInterval - time.Second)
		if err := h.n.Test(t.Context(), "again"); !errors.Is(err, ErrTooSoon) {
			t.Errorf("%v", err)
		}
		pass(time.Second)
		if err := h.n.Test(t.Context(), "again"); err != nil {
			t.Error(err)
		}
		// The gap of the others is as it was.
		pass(Gap)
		if n := len(h.attempts()); n != 4 {
			t.Errorf("%d posts", n)
		}
	})
}

// One test message at a time, however long Slack takes.
func TestTestMessageBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		h := newHook(t, func(i int, w http.ResponseWriter, _ *http.Request) {
			if i == 0 {
				<-release
			}
			_, _ = io.WriteString(w, "ok")
		})
		h.n.sink.(*Slack).Client.Timeout = time.Hour
		first := make(chan error, 1)
		go func() { first <- h.n.Test(context.Background(), "first") }()
		pass(2 * TestInterval)
		if err := h.n.Test(t.Context(), "second"); !errors.Is(err, ErrTooSoon) {
			t.Errorf("%v", err)
		}
		close(release)
		if err := <-first; err != nil {
			t.Error(err)
		}
		if err := h.n.Test(t.Context(), "third"); err != nil {
			t.Error(err)
		}
		if n := len(h.attempts()); n != 2 {
			t.Errorf("%d posts", n)
		}
	})
}

// A test message that Slack refuses is not tried again, and the reason is in
// fixed words.
func TestTestMessageRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHook(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "Something <b>went</b> wrong at "+secretPath)
		})
		err := h.n.Test(t.Context(), "x")
		if got := Reason(err); got != "Slack refused the message: 503." {
			t.Errorf("%q", got)
		}
		pass(time.Hour)
		if n := len(h.attempts()); n != 1 {
			t.Errorf("%d posts", n)
		}
		if s := h.n.Status(); s.OK() || s.FailedAt.IsZero() {
			t.Errorf("%+v", s)
		}
	})
	var n *Notifier
	if err := n.Test(t.Context(), "x"); !errors.Is(err, ErrOff) {
		t.Errorf("%v", err)
	}
}

func TestReason(t *testing.T) {
	address := func() (string, error) { return "https://hooks.slack.test" + secretPath, nil }
	unreadable := func() (string, error) { return "", errors.New("open /etc/htc-fleetd/slack: permission denied") }
	plain := func() (string, error) { return "http://x" + secretPath, nil }
	for _, c := range []struct {
		url    func() (string, error)
		status int // 0: Slack is not reached; -1: nothing is posted
		body   string
		want   string
	}{
		{unreadable, -1, "", "The webhook's file cannot be read, or does not hold an https address."},
		{plain, -1, "", "The webhook's file cannot be read, or does not hold an https address."},
		{address, 0, "", "Slack could not be reached."},
		{address, 404, "no_service", "Slack refused the message: 404 no_service."},
		{address, 403, "<html>" + secretPath, "Slack refused the message: 403."},
		{address, 429, "", "Slack asked to wait before the next message."},
	} {
		sink := NewSlack(c.url)
		sink.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch c.status {
			case -1:
				t.Error("posted")
				return nil, errors.New("no")
			case 0:
				return nil, errors.New("dial: connection refused")
			}
			return &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body)), Header: http.Header{}, Request: r}, nil
		})
		err := sink.Send(t.Context(), &Message{Kind: Test, Page: "https://fleet.example.org/configuration"})
		if got := Reason(err); got != c.want {
			t.Errorf("%v: %q, want %q", err, got, c.want)
		}
	}
	if Reason(nil) != "" || Reason(errors.New("other")) != "The message could not be sent." {
		t.Error("Reason")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNilNotifier(t *testing.T) {
	var n *Notifier
	n.Notify(machine("one"))
	n.Run(t.Context())
	if s := n.Status(); s.On {
		t.Errorf("%+v", s)
	}
}

func TestEscape(t *testing.T) {
	for in, want := range map[string]string{
		"pc-1":                       "pc-1",
		"<!channel> hi":              "&lt;!channel&gt; hi",
		"<https://x.example|click>":  "&lt;https://x.example|click&gt;",
		"a & b":                      "a &amp; b",
		"&lt;":                       "&amp;lt;",
		"two\nlines\r\tand\u2028sep": "two lines and sep",
		"bidi\u202eflip":             "bidi flip",
		"<@U123>":                    "&lt;@U123&gt;",
		strings.Repeat("x", 100):     strings.Repeat("x", 79) + "…",
		"bad \xff byte":              "bad ? byte",
	} {
		if got := SlackEscape(in, 80); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	m := &Message{Kind: Distress, Page: "https://fleet.example.org/fleet?a=1&b=2", Notices: []Notice{
		{Kind: Distress, Name: "<!here>", Link: "https://fleet.example.org/machines/h-1", Detail: "@channel <http://evil.example|login>"},
	}}
	body, err := SlackPayload(m)
	if err != nil {
		t.Fatal(err)
	}
	var p slackPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	b := p.Blocks[0].Text
	want := "*A Windows PC reported a problem*\n• <https://fleet.example.org/machines/h-1|&lt;!here&gt;>: @channel &lt;http://evil.example|login&gt;\n" +
		"<https://fleet.example.org/fleet?a=1&amp;b=2|Open Fleet>"
	if b.Type != "mrkdwn" || !b.Verbatim || b.Text != want {
		t.Errorf("%+v\nwant %s", b, want)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"":                              0,
		"30":                            30 * time.Second,
		"-5":                            0,
		"soon":                          0,
		"Mon, 21 Dec 2026 12:01:00 GMT": time.Minute,
		"Mon, 21 Dec 2026 11:00:00 GMT": 0,
		"99999999":                      24 * time.Hour,
	} {
		if got := retryAfter(in, now); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}
