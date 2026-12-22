package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Slack posts messages to an incoming webhook of Slack. The webhook's
// address is a secret: it is read for each message, and no error names it.
type Slack struct {
	// URL returns the webhook's address.
	URL    func() (string, error)
	Client *http.Client
}

// SlackTimeout bounds one post.
const SlackTimeout = 10 * time.Second

// Lengths of what comes from hosts and people, in characters.
const (
	maxName   = 80
	maxDetail = 200
)

// NewSlack makes a sink that posts to the address that url returns.
func NewSlack(url func() (string, error)) *Slack {
	return &Slack{URL: url, Client: &http.Client{Timeout: SlackTimeout}}
}

// CheckURL says whether s is an address that a webhook may have: https
// only. The error does not repeat it.
func CheckURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("the file does not hold an https address")
	}
	return nil
}

type slackText struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Verbatim bool   `json:"verbatim,omitempty"`
}

type slackBlock struct {
	Type string    `json:"type"`
	Text slackText `json:"text"`
}

type slackPayload struct {
	Text   string       `json:"text"`
	Blocks []slackBlock `json:"blocks"`
}

// SlackPayload is the body posted for m.
func SlackPayload(m *Message) ([]byte, error) {
	var b strings.Builder
	b.WriteString("*" + SlackEscape(m.Heading(), 200) + "*\n")
	for _, x := range m.Notices {
		b.WriteString("• ")
		name := SlackEscape(x.Name, maxName)
		if x.Link != "" && name != "" {
			fmt.Fprintf(&b, "<%s|%s>", SlackEscape(x.Link, 2000), name)
		} else {
			b.WriteString(name)
		}
		if d := SlackEscape(x.Detail, maxDetail); d != "" {
			if name != "" {
				b.WriteString(": ")
			}
			b.WriteString(d)
		}
		b.WriteString("\n")
	}
	if m.More > 0 {
		fmt.Fprintf(&b, "and %d more\n", m.More)
	}
	fmt.Fprintf(&b, "<%s|%s>", SlackEscape(m.Page, 2000), SlackEscape(m.OpenText(), 100))
	// verbatim: Slack does not turn names, addresses or @words into links
	// or mentions by itself.
	return json.Marshal(slackPayload{Text: SlackEscape(m.Heading(), 200),
		Blocks: []slackBlock{{Type: "section", Text: slackText{Type: "mrkdwn", Text: b.String(), Verbatim: true}}}})
}

// SlackEscape makes s one line of at most n characters that Slack shows as
// it is: <, > and & are escaped, so it can make neither a link nor a
// mention.
func SlackEscape(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n-1]) + "…"
	}
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// slackWord is an answer of Slack's that may be shown, such as no_service.
var slackWord = regexp.MustCompile(`^[a-z_]{1,40}$`)

// Send posts m.
func (s *Slack) Send(ctx context.Context, m *Message) error {
	addr, err := s.URL()
	if err == nil {
		err = CheckURL(addr)
	}
	if err != nil {
		return &addressError{err}
	}
	body, err := SlackPayload(m)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, bytes.NewReader(body))
	if err != nil {
		return &addressError{errors.New("the webhook's address is not usable")}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		// A url.Error names the address.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &RetryError{Err: &reachError{err}}
	}
	defer func() { _ = resp.Body.Close() }()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	answer := &answerError{status: resp.StatusCode}
	if w := strings.TrimSpace(string(text)); slackWord.MatchString(w) {
		answer.word = w
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return &RetryError{After: retryAfter(resp.Header.Get("Retry-After"), time.Now()), Err: answer}
	}
	return answer
}

// addressError is a webhook's address that cannot be read or used.
type addressError struct{ err error }

func (e *addressError) Error() string { return e.err.Error() }
func (e *addressError) Unwrap() error { return e.err }

// reachError is a post that did not reach Slack.
type reachError struct{ err error }

func (e *reachError) Error() string { return "could not reach Slack: " + e.err.Error() }
func (e *reachError) Unwrap() error { return e.err }

// answerError is Slack's answer to a post that it did not take: the status,
// and the word that came with it, if it is one that may be shown.
type answerError struct {
	status int
	word   string
}

func (e *answerError) Error() string {
	if e.word != "" {
		return fmt.Sprintf("the webhook answered %d %s", e.status, e.word)
	}
	return fmt.Sprintf("the webhook answered %d", e.status)
}

// Reason says in fixed words why a sink did not send a message. Of Slack's
// answer it gives only the status and a word such as no_service, and it
// never gives the webhook's address or the file's name.
func Reason(err error) string {
	var (
		addr   *addressError
		reach  *reachError
		answer *answerError
	)
	switch {
	case err == nil:
		return ""
	case errors.As(err, &addr):
		return "The webhook's file cannot be read, or does not hold an https address."
	case errors.As(err, &reach):
		return "Slack could not be reached."
	case errors.As(err, &answer) && answer.status == http.StatusTooManyRequests:
		return "Slack asked to wait before the next message."
	case errors.As(err, &answer) && answer.word != "":
		return fmt.Sprintf("Slack refused the message: %d %s.", answer.status, answer.word)
	case errors.As(err, &answer):
		return fmt.Sprintf("Slack refused the message: %d.", answer.status)
	}
	return "The message could not be sent."
}

// retryAfter reads a Retry-After header: seconds, or a date.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0
		}
		return time.Duration(min(n, int64(24*time.Hour/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
