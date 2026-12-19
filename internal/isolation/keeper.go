package isolation

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/bbockelm/htc-fleet/internal/panics"
)

// ErrUnsupported is why nothing can be isolated on this system: it is not
// Linux. The errors of NFTables, Follow and ReadNetwork wrap it there.
var ErrUnsupported = errors.New("isolation needs Linux")

// Kernel loads rules and tells whether it has them. NFTables is the real one.
type Kernel interface {
	// Load replaces the table with the rules and deletes the tables they
	// supersede, in one transaction.
	Load(*Rules) error
	// Has reports whether the kernel's table is exactly the rules.
	Has(*Rules) (bool, error)
}

// Status is what a pass found, once the kernel has the rules.
type Status struct {
	Rules *Rules
	// Loaded is whether this pass loaded them.
	Loaded bool
}

// Check is how often a Keeper looks again without being told to.
const Check = 5 * time.Second

// Changes says that the routes or the table may have changed. *Watcher is
// one.
type Changes interface {
	// Changes gets a value after news; it is closed when following stops.
	Changes() <-chan struct{}
	// Err says why following stopped.
	Err() error
	// Close stops following and waits until it has.
	Close()
}

// Keeper keeps the rules loaded: it makes them again and compares them with
// the kernel's table at once when there is news, and every Every otherwise,
// and loads them when they differ.
type Keeper struct {
	Kernel Kernel
	// Inputs gives what the rules are made from now. It is called for every
	// pass, so it should not wait long: look names up elsewhere and Poke when
	// they change.
	Inputs func(context.Context) (*Spec, error)
	// Watch subscribes to news, as Watch does. Run calls it before its first
	// pass, so that no change between the subscription and the first look
	// goes unseen. When following stops, the pass fails, as the guard
	// withdraws its report when it cannot read its sockets, and at the next
	// tick Run subscribes again before it looks. nil: Every only.
	Watch func(context.Context) (Changes, error)
	// Every is the time between passes without news; Check if zero.
	Every time.Duration
	// Report is called after each pass that leaves the kernel with the
	// rules; Fail after each that does not. Until a later Report, no zone
	// should be used. A pass that panics, in Inputs, Compile, the Kernel or
	// Report, fails with a *panics.Error, as does a subscription.
	Report func(Status)
	Fail   func(error)

	poke chan struct{}
}

// Poke asks for a pass, as when something Inputs gives changed. It does not
// wait.
func (k *Keeper) Poke() {
	select {
	case k.poke <- struct{}{}:
	default:
	}
}

// Run makes passes until ctx ends. The rules stay in the kernel when it
// returns.
func (k *Keeper) Run(ctx context.Context) error {
	if k.poke == nil {
		return errors.New("isolation: a Keeper must be made with NewKeeper")
	}
	every := k.Every
	if every <= 0 {
		every = Check
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	var sub Changes
	defer func() {
		if sub != nil {
			sub.Close()
		}
	}()
	var last *Rules
	for {
		var err error
		if k.Watch != nil && sub == nil {
			if sub, err = k.subscribe(ctx); err != nil {
				sub = nil
				if ctx.Err() != nil {
					return ctx.Err()
				}
				err = fmt.Errorf("isolation: following changes: %w", err)
				k.fail(err)
			}
		}
		if err == nil {
			last, err = k.pass(ctx, last)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// After a failure, news waits for the next tick, so that a table
		// that never comes out as loaded is not loaded again and again.
		quiet := err != nil
		for wait := true; wait; {
			var news <-chan struct{}
			if sub != nil && !quiet {
				news = sub.Changes()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				wait = false
			case _, ok := <-news:
				if ok {
					wait = false
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err() // a watcher stops when the context ends
				}
				err := sub.Err()
				if err == nil {
					err = errors.New("it stopped")
				}
				sub.Close()
				sub = nil
				k.fail(fmt.Errorf("isolation: changes are no longer followed: %w", err))
				quiet = true
			case <-k.poke:
				wait = false
			}
		}
	}
}

// subscribe is Watch, with a panic as its failure.
func (k *Keeper) subscribe(ctx context.Context) (sub Changes, err error) {
	err = panics.Catch("following changes", func() error {
		sub, err = k.Watch(ctx)
		return err
	})
	return sub, err
}

// pass makes the rules, and loads them if they are not the last ones loaded
// or not what the kernel has. It returns the rules the kernel has. A panic
// fails the pass.
func (k *Keeper) pass(ctx context.Context, last *Rules) (*Rules, error) {
	var kept *Rules
	err := panics.Catch("a pass of the isolation", func() error {
		spec, err := k.Inputs(ctx)
		if err != nil {
			return err
		}
		rules, err := Compile(spec)
		if err != nil {
			return err
		}
		kept, err = k.apply(rules, last)
		return err
	})
	if err != nil {
		if panics.As(err) != nil {
			err = fmt.Errorf("isolation: %w", err)
		}
		k.fail(err)
		return nil, err
	}
	return kept, nil
}

// apply loads the rules if need be. A failure is the caller's to report.
func (k *Keeper) apply(rules, last *Rules) (*Rules, error) {
	// Rules that changed are loaded; others are loaded if the kernel's table
	// is not them, as after something else changed it, or at the first pass
	// when the table that an earlier run loaded is not these rules. A table
	// that cannot be read, as when something else changes it meanwhile, is
	// loaded again.
	has := false
	if last == nil || reflect.DeepEqual(rules, last) {
		has, _ = k.Kernel.Has(rules)
	}
	var err error
	loaded := !has
	if loaded {
		if err = k.Kernel.Load(rules); err == nil {
			if has, err = k.Kernel.Has(rules); err == nil && !has {
				err = errors.New("the rules were loaded but the kernel does not list them")
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("isolation: %w", err)
	}
	if k.Report != nil {
		k.Report(Status{Rules: rules, Loaded: loaded})
	}
	return rules, nil
}

func (k *Keeper) fail(err error) {
	if k.Fail != nil {
		k.Fail(err)
	}
}

// NewKeeper makes a Keeper; set its other fields before Run.
func NewKeeper(kernel Kernel, inputs func(context.Context) (*Spec, error)) *Keeper {
	return &Keeper{Kernel: kernel, Inputs: inputs, poke: make(chan struct{}, 1)}
}
