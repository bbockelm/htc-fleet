package panics

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCatch(t *testing.T) {
	want := errors.New("no")
	if err := Catch("x", func() error { return want }); err != want { //nolint:errorlint // the very error
		t.Errorf("an error is passed on as it is, got %v", err)
	}
	if err := Catch("x", func() error { return nil }); err != nil {
		t.Errorf("got %v", err)
	}
	err := Catch("the part", func() error {
		_ = element(nil, 1) // a runtime error
		return nil
	})
	e := As(err)
	if e == nil {
		t.Fatalf("a panic is not an *Error: %v", err)
	}
	if e.What != "the part" || !strings.Contains(err.Error(), "the part panicked: runtime error: index out of range") {
		t.Errorf("got %q", err)
	}
	if !strings.Contains(e.Stack, "TestCatch") {
		t.Errorf("the stack does not say where:\n%s", e.Stack)
	}
	if err := Catch("nil", func() error { panic(nil) }); As(err) == nil {
		t.Errorf("panic(nil) is a panic too: %v", err)
	}
}

func TestCatchKeepsTheStackOfAnotherGoroutine(t *testing.T) {
	inner := make(chan error)
	go func() { inner <- Catch("inner", func() error { panic("deep") }) }()
	first := <-inner
	err := Catch("outer", func() error { panic(first) })
	if e := As(err); e == nil || e.What != "inner" || e.Stack != As(first).Stack {
		t.Errorf("got %v", err)
	}
}

func TestAs(t *testing.T) {
	if As(nil) != nil || As(errors.New("x")) != nil {
		t.Error("not a panic")
	}
	p := &Error{What: "x", Value: 1}
	if As(fmt.Errorf("wrapped: %w", p)) != p {
		t.Error("a wrapped panic is one")
	}
}

func TestLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		log := slog.New(slog.NewTextHandler(&out, nil))
		var l Limiter
		boom := func(what string) error { return Catch(what, func() error { panic("boom") }) }
		l.Log(log, errors.New("not a panic"))
		l.Log(log, boom("a"))
		l.Log(log, boom("a"))
		l.Log(log, boom("b"))
		l.Log(log, boom("a"))
		if n := strings.Count(out.String(), "recovered from a panic"); n != 2 {
			t.Fatalf("want the first of each part, got %d:\n%s", n, out.String())
		}
		if !strings.Contains(out.String(), "stack=") || !strings.Contains(out.String(), "part=b") {
			t.Errorf("got %s", out.String())
		}
		out.Reset()
		time.Sleep(quiet)
		l.Log(log, boom("a"))
		if !strings.Contains(out.String(), "unreported=2") {
			t.Errorf("after a while the next is reported, with how many were not: %s", out.String())
		}
	})
}

// element is s[i], for a panic of the runtime's own.
func element(s []int, i int) int { return s[i] }
