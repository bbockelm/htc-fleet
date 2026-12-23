package server

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/windows/distress"
)

// webDistress is a report of a Windows PC about its own part of the host,
// when the host itself could not report.
type webDistress struct {
	At      time.Time `json:"at"`
	MadeAt  time.Time `json:"made_at"` // by the PC's clock
	Problem string    `json:"problem"`
	Log     []string  `json:"log"`
}

// distressed is the last report of a host's Windows side, if nothing came
// from the host itself since.
func distressed(h *store.Host) *store.Distress {
	if d := h.Distress; d != nil && d.At.After(h.SeenAt) {
		return d
	}
	return nil
}

// apiDistress takes a report that the Windows side of a host signed with the
// key that the host gave when it enrolled. That is all that the key is for.
func (s *Server) apiDistress(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.distressLimit.allow(s.clientIP(r)) {
		tooFast(w, "too many reports from this network")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, distress.MaxBody))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		apiError(w, http.StatusRequestEntityTooLarge, errInvalidRequest, "the report is too large")
		return
	}
	var u *distress.Unverified
	if err == nil {
		u, err = distress.Parse(body)
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "the body is not a report")
		return
	}
	unknown := func() {
		apiError(w, http.StatusForbidden, "unknown_key", "no machine here has this key, or it did not sign this")
	}
	h, err := s.store.HostByReportingKey(r.Context(), u.Key())
	if errors.Is(err, store.ErrNotFound) {
		unknown()
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	report, err := u.Verify()
	if err != nil {
		unknown()
		return
	}
	d := &store.Distress{Claimed: report.Time, Problem: cleanText(report.Problem, maxMessage)}
	for _, l := range report.Log {
		d.Log = append(d.Log, cleanText(l, distress.MaxLine))
	}
	was := distressed(h)
	switch err := s.store.SaveDistress(r.Context(), h.ID, u.Key(), d); {
	case errors.Is(err, store.ErrNotNewer):
		apiError(w, http.StatusConflict, "not_newer", "a report's time must be later than the last one's, and close to the present")
		return
	case errors.Is(err, store.ErrTooSoon):
		w.Header().Set("Retry-After", "3600")
		apiError(w, http.StatusTooManyRequests, errSlowDown, "this machine sent a report not long ago")
		return
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrRevoked), errors.Is(err, store.ErrState):
		unknown()
		return
	case err != nil:
		s.apiFail(w, r, err)
		return
	}
	s.log.Warn("a Windows PC reported a problem", "host", h.ID, "problem", d.Problem)
	if was == nil {
		s.notifyDistress(h, d.Problem)
	}
	w.WriteHeader(http.StatusNoContent)
}
