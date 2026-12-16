package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/bbockelm/htc-zygote/internal/fleetd/store"
)

// Refusals are recorded, but anybody can cause them, so only some are for
// each source and in all. The others are counted.
const (
	refusalsPerMinute, refusalsBurst       = 2, 20
	allRefusalsPerMinute, allRefusalsBurst = 20, 200
	// revokedEvery is how often it is noted that a revoked host asked again.
	revokedEvery = time.Hour
)

// stranger is whoever has not shown who they are.
func stranger(ip string) store.Actor {
	return store.Actor{Principal: "unknown", Name: "somebody unknown", Peer: ip}
}

// noteLimited adds an entry to the audit log unless there were too many for
// key lately. It does not fail a request.
func (s *Server) noteLimited(ctx context.Context, key string, a store.Actor, e store.Event, hostID, detail string, f store.Fields) {
	if !s.refusalLimit.allow(key) || !s.allRefusals.allow("") {
		s.omitted.Add(1)
		return
	}
	if err := s.store.Audit(context.WithoutCancel(ctx), a, e, hostID, detail, f); err != nil {
		s.log.Error("writing the audit log", "event", e.Name, "err", err)
	}
}

// refused records that somebody was refused something.
func (s *Server) refused(r *http.Request, a store.Actor, e store.Event, hostID, reason, detail string) {
	key := a.Principal
	if key == "unknown" {
		key = a.Peer
	}
	f := store.Fields{"Reason": reason}
	if r.Pattern != "" {
		f["Request"] = r.Pattern
	}
	s.noteLimited(r.Context(), key, a, e, hostID, detail, f)
}

// refusedRevoked records that a revoked host is still asking.
func (s *Server) refusedRevoked(r *http.Request, h *store.Host) {
	if s.revokedLimit.allow(h.ID) {
		s.refused(r, store.HostActor(h, s.clientIP(r)), store.AccessRefused, h.ID, "revoked", "The machine was revoked, and still asks.")
	}
}

// noteOmitted says how many entries were left out since the last time.
func (s *Server) noteOmitted(ctx context.Context) error {
	n := s.omitted.Swap(0)
	if n == 0 {
		return nil
	}
	err := s.store.Audit(ctx, store.Service, store.RefusalsOmitted, "", fmt.Sprintf("%d of them.", n), store.Fields{"Count": n})
	if err != nil {
		s.omitted.Add(n)
	}
	return err
}
