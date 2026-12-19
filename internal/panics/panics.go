// Package panics turns a panic in one part of a program into that part's
// failure, so that the rest goes on.
//
// recover works only when the function that a defer statement names calls it
// itself, so Catch has its own deferred function, in the frame that calls f.
// Do not call recover in a helper of a deferred function: it would return nil
// and the panic would go on.
package panics

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

// Error is a panic that was recovered.
type Error struct {
	What  string // the part of the program that panicked
	Value any    // what was passed to panic
	Stack string // of the goroutine, where it panicked
}

func (e *Error) Error() string { return fmt.Sprintf("%s panicked: %v", e.What, e.Value) }

// Catch runs f and returns what it returns. If f panics, it returns an *Error
// instead. A panic whose value is an *Error, as Catch returned in another
// goroutine and the caller passed on, keeps its own stack.
func Catch(what string, f func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(*Error); ok {
				err = e
				return
			}
			err = &Error{What: what, Value: v, Stack: string(debug.Stack())}
		}
	}()
	return f()
}

// As returns the panic that err is or wraps, or nil.
func As(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// quiet is how long a Limiter waits between reports of the same part, if
// Every is zero.
const quiet = 5 * time.Minute

// Limiter spaces out the reports of panics: of each part the first at once,
// and after that one in each Every, with how many there were. The zero value
// is ready to use.
type Limiter struct {
	Every time.Duration

	mu    sync.Mutex
	parts map[string]*seen
}

type seen struct {
	at      time.Time // of the last report
	skipped int       // since
}

// Log reports a panic at level Error, with its stack, unless one of the same
// part was reported less than Every ago. It does nothing if err is not a
// panic.
func (l *Limiter) Log(log *slog.Logger, err error) {
	e := As(err)
	if e == nil {
		return
	}
	every := l.Every
	if every <= 0 {
		every = quiet
	}
	l.mu.Lock()
	if l.parts == nil {
		l.parts = map[string]*seen{}
	}
	s := l.parts[e.What]
	if s == nil {
		s = &seen{}
		l.parts[e.What] = s
	}
	now := time.Now()
	if !s.at.IsZero() && now.Sub(s.at) < every {
		s.skipped++
		l.mu.Unlock()
		return
	}
	skipped := s.skipped
	s.at, s.skipped = now, 0
	l.mu.Unlock()
	log.Error("recovered from a panic; that part failed, and the rest goes on",
		"part", e.What, "panic", fmt.Sprint(e.Value), "unreported", skipped, "stack", e.Stack)
}
