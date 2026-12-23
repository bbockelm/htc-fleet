package agent

import (
	"context"
	"time"
)

// meteredEvery is how often the agent asks whether the network is metered.
const meteredEvery = 15 * time.Second

// meteredSource says whether the machine's network is metered. An error
// counts as not metered.
type meteredSource func(ctx context.Context) (bool, error)

// watchMetered tells components, in RUN/host/owner, whether the network is
// metered, and logs each change. With no source it does nothing.
func (a *Agent) watchMetered(ctx context.Context) {
	if a.metered == nil {
		return
	}
	tick := time.NewTicker(meteredEvery)
	defer tick.Stop()
	var known, was bool
	failed := ""
	for {
		ask, cancel := context.WithTimeout(ctx, 5*time.Second)
		now, err := a.metered(ask)
		cancel()
		why := ""
		if err != nil {
			now, why = false, err.Error()
		}
		if why != failed && ctx.Err() == nil {
			if why != "" {
				a.log.Info("whether the network is metered cannot be told; it counts as not metered", "error", why)
			}
			failed = why
		}
		if !known || now != was {
			if err := a.files.setMetered(now); err != nil {
				a.log.Error("could not tell components whether the network is metered", "error", err)
			} else {
				switch {
				case now:
					a.log.Info("the network is metered; no job starts")
				case known:
					a.log.Info("the network is no longer metered")
				}
				known, was = true, now
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}
