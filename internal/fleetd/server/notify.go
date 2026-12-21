package server

import (
	"context"
	"net/http"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/notify"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// newNotifier tells staff through the Slack webhook of the configuration, or
// is nil if there is none. A webhook that cannot be used now is logged, and
// tried at each message.
func (s *Server) newNotifier(transport http.RoundTripper) *notify.Notifier {
	file := s.cfg.SlackWebhookFile
	if file == "" {
		return nil
	}
	read := func() (string, error) { return config.ReadSecret(file) }
	sink := notify.NewSlack(read)
	if transport != nil {
		sink.Client.Transport = transport
	}
	addr, err := read()
	if err == nil {
		err = notify.CheckURL(addr)
	}
	if err != nil {
		s.log.Warn("Slack notifications cannot be sent until the webhook's file is fixed", "setting", "FLEETD_SLACK_WEBHOOK_FILE",
			"err", err.Error())
	}
	return notify.New(sink, s.cfg.PublicURL, s.log)
}

func (s *Server) page(path string) string { return s.cfg.PublicURL + path }

// notifyWaiting tells staff of a machine that waits for their approval.
func (s *Server) notifyWaiting(h *store.Host) {
	detail := "added by " + display(h.OwnerName, h.Owner)
	if n := h.Machine.Hostname; n != "" && n != h.Label {
		detail = n + ", " + detail
	}
	s.notify.Notify(notify.Notice{Kind: notify.MachineWaiting, Name: h.Label, Link: s.page("/machines/" + h.ID), Detail: detail})
}

// notifyDistress tells staff of a Windows PC that reported a problem.
func (s *Server) notifyDistress(h *store.Host, problem string) {
	s.notify.Notify(notify.Notice{Kind: notify.Distress, Name: h.Label, Link: s.page("/machines/" + h.ID),
		Detail: problem + " (owned by " + display(h.OwnerName, h.Owner) + ")"})
}

// trailBrokenQuiet is how long after a machine's trail was found broken
// another break of it is not told.
const trailBrokenQuiet = 24 * time.Hour

// notifyTrailBroken tells staff of a machine whose audit trail is broken,
// unless its trail was found broken within trailBrokenQuiet. Call it before
// the audit log has the new break.
func (s *Server) notifyTrailBroken(ctx context.Context, h *store.Host, problems int) {
	if s.notify == nil {
		return
	}
	last, err := s.store.LastAuditAt(ctx, store.TrailBroken, h.ID)
	if err != nil {
		s.log.Warn("reading the audit log", "err", err)
		return
	}
	if !last.IsZero() && time.Since(last) < trailBrokenQuiet {
		return
	}
	s.notify.Notify(notify.Notice{Kind: notify.TrailBroken, Name: h.Label, Link: s.page("/machines/" + h.ID),
		Detail: count(problems, "problem") + " (owned by " + display(h.OwnerName, h.Owner) + ")"})
}

// webNotifications is whether staff are told through Slack, and when a
// message was last sent and last given up.
type webNotifications struct {
	On       bool       `json:"on"`
	SentAt   *time.Time `json:"sent_at"`
	FailedAt *time.Time `json:"failed_at"`
	Problem  string     `json:"problem,omitempty"`
}

func (s *Server) notifications() webNotifications {
	st := s.notify.Status()
	out := webNotifications{On: st.On, SentAt: timeOrNil(st.SentAt), FailedAt: timeOrNil(st.FailedAt)}
	if !st.FailedAt.IsZero() {
		out.Problem = st.Problem
	}
	return out
}
