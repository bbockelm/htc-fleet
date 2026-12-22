package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/notify"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// journaler copies the audit log, which is a table, to a journal that other
// programs can collect. The table decides: an entry is written there first,
// with the change it is about, and copied afterwards. Each record names its
// entry, so that after an interruption the copying goes on with the first
// entry that the journal lacks.
type journaler struct {
	store   *store.Store
	journal *audit.Journal
	log     *slog.Logger

	syncing sync.Mutex
	mark    store.Journaled
	look    bool // read in the journal how far it is, after a failed write
	unsaved bool // the database does not have the mark yet

	mu      sync.Mutex
	problem string
}

const (
	journalBatch = 500
	// journalRetry is how long a failed write is left before another try.
	journalRetry = 30 * time.Second
	// entryField names a record's entry in the table.
	entryField = "Entry"
)

func journalPath(dataDir string) string {
	return filepath.Join(dataDir, "audit", audit.FileName("FLEETD"))
}

// openJournal opens the journal. If it was cut short or replaced, the audit
// log says so and staff are told.
func openJournal(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger, tell *notify.Notifier) (*journaler, error) {
	path := journalPath(cfg.DataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	mark, err := st.Journaled(ctx)
	if err != nil {
		return nil, err
	}
	j, err := audit.Open(audit.Options{Path: path, MaxSize: journalFileMB << 20, MaxNum: journalFiles,
		FlushInterval: time.Second, Host: host, Subsys: "FLEETD", DaemonName: cfg.PublicURL, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("the audit journal: %w", err)
	}
	k := &journaler{store: st, journal: j, log: log, mark: mark, look: true}
	stats := j.Stats()
	if mark.Stream != "" && (stats.StreamID != mark.Stream || stats.Seq < mark.Seq) {
		detail := fmt.Sprintf("It had entries up to %d of this log, as record %d of %s, and now has %d records of %s. "+
			"What is gone is still in this log, and is not written to the journal again.", mark.Entry, mark.Seq, mark.Stream, stats.Seq, stats.StreamID)
		log.Error("the audit journal was cut short or replaced", "path", path, "detail", detail)
		if err := st.Audit(ctx, store.Service, store.JournalCut, "", detail,
			store.Fields{"LastEntry": mark.Entry, "Stream": mark.Stream, "Seq": mark.Seq, "FoundStream": stats.StreamID, "FoundSeq": stats.Seq}); err != nil {
			return nil, errors.Join(err, j.Close())
		}
		tell.Notify(notify.Notice{Kind: notify.JournalCut, Detail: "It was cut short or replaced. The audit log still has every entry."})
		k.mark.Seq = 0
	}
	return k, nil
}

// sync copies every entry that the journal lacks, and returns once they are
// on disk.
func (k *journaler) sync(ctx context.Context) error {
	k.syncing.Lock()
	defer k.syncing.Unlock()
	err := k.copy(ctx)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.problem = ""
	if err != nil {
		k.problem = err.Error()
	}
	return err
}

func (k *journaler) copy(ctx context.Context) error {
	if k.look {
		entry, err := lastEntry(k.journal.Path(), k.mark.Seq+1)
		if err != nil {
			return err
		}
		if entry > k.mark.Entry {
			k.mark.Entry, k.unsaved = entry, true
		}
		k.look = false
	}
	for {
		if k.unsaved {
			stats := k.journal.Stats()
			k.mark.Stream, k.mark.Seq = stats.StreamID, stats.Seq
			if err := k.store.SetJournaled(ctx, k.mark); err != nil {
				return err
			}
			k.unsaved = false
		}
		entries, err := k.store.Unjournaled(ctx, k.mark.Entry, journalBatch)
		if err != nil || len(entries) == 0 {
			return err
		}
		for i := range entries {
			k.journal.RecordApp(ctx, journalEvent(&entries[i]))
		}
		if err := k.journal.Flush(context.WithoutCancel(ctx)); err != nil {
			k.look = true
			return fmt.Errorf("writing the audit journal: %w", err)
		}
		k.mark.Entry, k.unsaved = entries[len(entries)-1].ID, true
	}
}

// lastEntry returns the highest entry that the journal names in its records
// from a number on.
func lastEntry(path string, from int64) (int64, error) {
	r, err := audit.NewReader(path, from)
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	var last int64
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return last, nil
		}
		if err != nil {
			return 0, fmt.Errorf("reading the audit journal: %w", err)
		}
		if l.Ad == nil {
			continue
		}
		if d, err := l.Ad.EvaluateAttr(audit.AttrDetails).ClassAdValue(); err == nil {
			if n, ok := d.EvaluateAttrInt(entryField); ok {
				last = max(last, n)
			}
		}
	}
}

func journalEvent(e *store.AuditEntry) audit.AppEvent {
	name := e.Event
	if name == "" {
		name = "fleet.other"
	}
	out := audit.NewAppEvent(name, e.Actor.Principal)
	out.Time, out.Outcome, out.Peer, out.Target = e.At, e.Outcome, e.Actor.Peer, e.HostID
	out.Details = map[string]any{}
	if len(e.Fields) > 0 {
		dec := json.NewDecoder(bytes.NewReader(e.Fields))
		dec.UseNumber()
		var f map[string]any
		if dec.Decode(&f) == nil { // if not, Text says it, too
			out.Details = f
		}
		for name, v := range f {
			if n, ok := v.(json.Number); ok {
				if f[name] = n.String(); !strings.ContainsAny(n.String(), ".eE") {
					f[name], _ = n.Int64()
				}
			} else if v == nil {
				delete(f, name)
			}
		}
	}
	out.Details[entryField] = e.ID
	out.Details["ActorName"] = e.Actor.Name
	out.Details["Text"] = e.Action + ". " + e.Detail
	return out
}

// follow copies entries as they come until ctx ends.
func (k *journaler) follow(ctx context.Context) {
	for {
		var again <-chan time.Time
		if err := k.sync(ctx); err != nil && ctx.Err() == nil {
			k.log.Error("the audit journal is behind the audit log", "err", err)
			again = time.After(journalRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-k.store.Audited():
		case <-again:
		}
	}
}

// state is what the journal lacks, and why.
func (k *journaler) state(ctx context.Context) (behind int, problem string, err error) {
	k.mu.Lock()
	problem = k.problem
	k.mu.Unlock()
	if problem == "" {
		return 0, "", nil // at most a moment behind
	}
	mark, err := k.store.Journaled(ctx)
	if err == nil {
		behind, err = k.store.CountUnjournaled(ctx, mark.Entry)
	}
	return behind, problem, err
}

func (k *journaler) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTime)
	defer cancel()
	return errors.Join(k.sync(ctx), k.journal.Close())
}
