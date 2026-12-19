package isolation

import (
	"context"
	"errors"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	"github.com/bbockelm/htc-fleet/internal/panics"
)

// receive passes on what a socket says, by calling news, until ctx ends or
// reading fails. Notifications that the kernel could not deliver count as
// news. A panic, as in relevant, ends it as a failure does. It returns why it
// stopped, or nil if ctx ended.
func receive(ctx context.Context, read func() ([]netlink.Message, error), relevant func([]netlink.Message) bool, news func()) error {
	return panics.Catch("following the kernel's notifications", func() error {
		for {
			msgs, err := read()
			switch {
			case ctx.Err() != nil:
				return nil
			case errors.Is(err, unix.ENOBUFS):
				news() // lost: anything may have changed
			case err != nil:
				return err
			case relevant(msgs):
				news()
			}
		}
	})
}
