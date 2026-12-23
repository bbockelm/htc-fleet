// Package notify tells staff when something needs them. Notices are taken
// at once, without waiting, and sent later, those of one kind together.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Kind is what a notice is about. Notices of one kind are sent together.
type Kind int

// The kinds of notices.
const (
	MachineWaiting Kind = iota + 1 // a machine waits for staff approval
	UpdateStopped                  // an update of htc-zygote stopped
	CommitRefused                  // a commit of the fleet's repository was refused
	Distress                       // a Windows PC reported a problem
	TeamWaiting                    // a new team waits to be made visible
	JournalCut                     // the audit journal was cut short or replaced
	TrailBroken                    // a machine's audit trail is broken
	NotInPool                      // the collector of a machine's pool lacks it
	Test                           // staff asked for a test message
)

type kindText struct {
	one, many string // headings; many has %d
	page      string // where staff act, under the service's URL
	open      string // the link to it
	name      string // for the log
}

var kinds = map[Kind]kindText{
	MachineWaiting: {"A machine is waiting for approval", "%d machines are waiting for approval", "/approvals", "Open Approvals", "machine waiting"},
	UpdateStopped:  {"An update of htc-zygote was stopped", "%d updates of htc-zygote were stopped", "/configuration#updates", "Open Configuration", "update stopped"},
	CommitRefused:  {"A commit to the fleet repository was refused", "%d commits to the fleet repository were refused", "/configuration", "Open Configuration", "commit refused"},
	Distress:       {"A Windows PC reported a problem", "%d Windows PCs reported a problem", "/fleet", "Open Fleet", "distress"},
	TeamWaiting:    {"A new team is waiting to be made visible", "%d new teams are waiting to be made visible", "/teams", "Open Teams", "team waiting"},
	JournalCut:     {"The audit journal was cut short or replaced", "The audit journal was cut short or replaced %d times", "/audit", "Open Audit log", "journal cut"},
	TrailBroken:    {"A machine's audit trail is broken", "%d machines' audit trails are broken", "/audit", "Open Audit log", "trail broken"},
	NotInPool:      {"A machine is missing from its pool", "%d machines are missing from their pools", "/fleet", "Open Fleet", "not in pool"},
	Test:           {"A test message", "%d test messages", "/configuration", "Open Configuration", "test"},
}

func (k Kind) String() string { return kinds[k].name }

// Notice is one thing that needs staff. Name and Detail may come from hosts
// or people; a sink makes them safe to show.
type Notice struct {
	Kind Kind
	// Name is what it is about, such as a machine's name. Link, if not
	// empty, is its page.
	Name, Link string
	// Detail follows the name.
	Detail string
}

// Message is the notices of one kind that are sent together.
type Message struct {
	Kind    Kind
	Notices []Notice
	More    int    // of this kind, beyond Notices
	Page    string // where staff act on them
}

// Heading says what the message is about, in words of this package only.
func (m *Message) Heading() string {
	t := kinds[m.Kind]
	if n := len(m.Notices) + m.More; n > 1 {
		return fmt.Sprintf(t.many, n)
	}
	return t.one
}

// OpenText is the text of the link to Page.
func (m *Message) OpenText() string { return kinds[m.Kind].open }

// Sink delivers a message somewhere.
type Sink interface {
	Send(ctx context.Context, m *Message) error
}

// RetryError means that a sink may try again, at the earliest After from
// now. Any other error from a sink is final.
type RetryError struct {
	After time.Duration
	Err   error
}

func (e *RetryError) Error() string { return e.Err.Error() }
func (e *RetryError) Unwrap() error { return e.Err }

// Status is what became of messages.
type Status struct {
	On       bool      // there is a sink
	SentAt   time.Time // of the last message that was sent
	FailedAt time.Time // of the last message that was given up
	Problem  string    // why that one was not sent
}

// OK says whether the last message was sent.
func (s Status) OK() bool { return !s.SentAt.IsZero() && !s.SentAt.Before(s.FailedAt) }

// Limits of delivery.
const (
	// Window is how long notices of a kind are gathered after the first.
	Window = 30 * time.Second
	// Gap is the least time between two messages of a kind.
	Gap = 5 * time.Minute
	// GiveUp is how long a message is tried.
	GiveUp = 15 * time.Minute
	// MaxListed is how many notices a message lists; the others are
	// counted.
	MaxListed = 10

	firstBackoff = 5 * time.Second
	maxBackoff   = 2 * time.Minute
)

type batch struct {
	notices []Notice
	more    int
	since   time.Time
}

// Notifier gathers notices and sends them. A nil Notifier takes notices and
// sends nothing.
type Notifier struct {
	sink Sink
	base string // the service's URL, without a trailing slash
	log  *slog.Logger

	mu      sync.Mutex
	pending map[Kind]*batch
	last    map[Kind]time.Time // of the last message of each kind
	status  Status
	wake    chan struct{}
	testing bool      // a test message is being sent
	tested  time.Time // when the last test message was started
}

// New makes a notifier that sends to sink. base is the service's URL.
func New(sink Sink, base string, log *slog.Logger) *Notifier {
	return &Notifier{sink: sink, base: base, log: log, pending: map[Kind]*batch{}, last: map[Kind]time.Time{},
		status: Status{On: true}, wake: make(chan struct{}, 1)}
}

// Notify takes a notice. It never waits.
func (n *Notifier) Notify(x Notice) {
	if n == nil {
		return
	}
	n.mu.Lock()
	b := n.pending[x.Kind]
	if b == nil {
		b = &batch{since: time.Now()}
		n.pending[x.Kind] = b
	}
	if len(b.notices) < MaxListed {
		b.notices = append(b.notices, x)
	} else {
		b.more++
	}
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Status says whether there is a sink and what became of the last message.
func (n *Notifier) Status() Status {
	if n == nil {
		return Status{}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.status
}

// Run sends messages until ctx ends. Notices not sent by then are dropped.
func (n *Notifier) Run(ctx context.Context) {
	if n == nil {
		return
	}
	for {
		m, wait := n.next(time.Now())
		if m != nil {
			n.deliver(ctx, m)
			continue
		}
		var timer *time.Timer
		var fire <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			fire = timer.C
		}
		select {
		case <-ctx.Done():
		case <-n.wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// next takes the message that is due, or says how long until one is: 0 if
// none waits.
func (n *Notifier) next(now time.Time) (*Message, time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var first Kind
	var due time.Time
	for k, b := range n.pending {
		d := b.since.Add(Window)
		if last, ok := n.last[k]; ok && last.Add(Gap).After(d) {
			d = last.Add(Gap)
		}
		if first == 0 || d.Before(due) || (d.Equal(due) && k < first) {
			first, due = k, d
		}
	}
	if first == 0 {
		return nil, 0
	}
	if due.After(now) {
		return nil, due.Sub(now)
	}
	b := n.pending[first]
	delete(n.pending, first)
	return &Message{Kind: first, Notices: b.notices, More: b.more, Page: n.base + kinds[first].page}, 0
}

// deliver sends a message, again after a failure that may pass, until
// GiveUp.
func (n *Notifier) deliver(ctx context.Context, m *Message) {
	start := time.Now()
	backoff := firstBackoff
	for {
		err := n.sink.Send(ctx, m)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			n.done(m.Kind, "")
			return
		}
		var retry *RetryError
		if !errors.As(err, &retry) {
			n.fail(m, err)
			return
		}
		wait := max(retry.After, backoff)
		backoff = min(2*backoff, maxBackoff)
		if time.Since(start)+wait > GiveUp {
			n.fail(m, err)
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (n *Notifier) fail(m *Message, err error) {
	n.log.Warn("a notification to staff was not sent", "kind", m.Kind.String(), "notices", len(m.Notices)+m.More, "reason", err.Error())
	n.done(m.Kind, err.Error())
}

func (n *Notifier) done(k Kind, problem string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	n.last[k] = now
	if problem == "" {
		n.status.SentAt = now
	} else {
		n.status.FailedAt, n.status.Problem = now, problem
	}
}

// TestInterval is the least time between the starts of two test messages.
const TestInterval = 10 * time.Second

// Why Test sent nothing.
var (
	ErrOff     = errors.New("there is nowhere to send messages")
	ErrTooSoon = errors.New("a test message is being sent, or was sent a moment ago")
)

// Test sends a message that says it is a test, with detail, at once: neither
// the window nor the gap holds it back, and it is tried only once. It is
// refused while another is sent and until TestInterval after the last one
// started. Its outcome is recorded as a message's.
func (n *Notifier) Test(ctx context.Context, detail string) error {
	if n == nil {
		return ErrOff
	}
	now := time.Now()
	n.mu.Lock()
	if n.testing || !n.tested.IsZero() && now.Sub(n.tested) < TestInterval {
		n.mu.Unlock()
		return ErrTooSoon
	}
	n.testing, n.tested = true, now
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.testing = false
		n.mu.Unlock()
	}()
	m := &Message{Kind: Test, Notices: []Notice{{Kind: Test, Detail: detail}}, Page: n.base + kinds[Test].page}
	if err := n.sink.Send(ctx, m); err != nil {
		n.fail(m, err)
		return err
	}
	n.done(Test, "")
	return nil
}
