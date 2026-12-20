package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

func TestRefresh(t *testing.T) {
	const stale = "a unit is from another version"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, c := range map[string]struct {
		outside error
		after   string
		want    string
	}{
		"rewritten":       {nil, "", ""},
		"still stale":     {nil, "the slice is from another version", "the slice is from another version"},
		"systemd refused": {errors.New("access denied"), stale, stale + " (could not rewrite them: access denied)"},
	} {
		t.Run(name, func(t *testing.T) {
			ran := false
			got := refresh(t.Context(), log, stale, func(context.Context) error { ran = true; return c.outside },
				func() string { return c.after })
			if !ran || got != c.want {
				t.Errorf("ran %v, notice %q", ran, got)
			}
		})
	}
}

