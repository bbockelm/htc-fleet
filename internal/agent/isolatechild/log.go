package isolatechild

import (
	"context"
	"log/slog"
	"slices"
)

// logBudget bounds the attributes of one record, so that it fits a line.
const logBudget = MaxMessage / 2

// LogHandler sends the records of the process to the agent, as Log messages.
type LogHandler struct {
	w      *Writer
	attrs  []string // from WithAttrs, flattened
	prefix string   // from WithGroup
}

// NewLogHandler sends records through w.
func NewLogHandler(w *Writer) *LogHandler { return &LogHandler{w: w} }

// Enabled is true: the agent's handler decides.
func (*LogHandler) Enabled(context.Context, slog.Level) bool { return true }

// Handle sends the record. Attributes beyond the limits are cut or left out.
func (h *LogHandler) Handle(_ context.Context, r slog.Record) error {
	l := &Log{Level: int(r.Level), Msg: clip(r.Message, maxMsg), Attrs: slices.Clone(h.attrs)}
	r.Attrs(func(a slog.Attr) bool {
		l.Attrs = flatten(l.Attrs, h.prefix, a)
		return true
	})
	budget := logBudget
	var kept []string
	for n := 0; n+1 < len(l.Attrs) && len(kept) < 2*maxAttrs; n += 2 {
		k, v := clip(l.Attrs[n], maxKey), clip(l.Attrs[n+1], maxValue)
		if budget -= len(k) + len(v); budget < 0 {
			break
		}
		kept = append(kept, k, v)
	}
	l.Attrs = kept
	return h.w.Send(Message{Log: l})
}

// WithAttrs adds attributes to every record.
func (h *LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := *h
	out.attrs = slices.Clone(h.attrs)
	for _, a := range attrs {
		out.attrs = flatten(out.attrs, h.prefix, a)
	}
	return &out
}

// WithGroup names the attributes that follow with the group.
func (h *LogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	out := *h
	out.prefix = h.prefix + name + "."
	return &out
}

// flatten appends a's keys and values, a group's as "group.key".
func flatten(to []string, prefix string, a slog.Attr) []string {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, g := range v.Group() {
			to = flatten(to, prefix, g)
		}
		return to
	}
	if a.Key == "" {
		return to
	}
	return append(to, prefix+a.Key, v.String())
}
