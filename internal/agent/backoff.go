package agent

import (
	"context"
	"math/rand/v2"
	"time"
)

// backoff spaces out attempts at something outside this machine: a second at
// first, doubling to a maximum, less up to half at random so that hosts that
// lost the service together do not come back together.
type backoff struct {
	n   int
	max time.Duration // five minutes if zero
}

func (b *backoff) next() time.Duration {
	limit := b.max
	if limit == 0 {
		limit = 5 * time.Minute
	}
	d := limit
	if b.n < 20 {
		d = min(limit, time.Second<<b.n)
	}
	b.n++
	return d/2 + rand.N(d/2+1) //nolint:gosec // not a secret
}

func (b *backoff) wait(ctx context.Context) bool { return sleep(ctx, b.next()) }
