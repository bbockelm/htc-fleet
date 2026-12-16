package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"authelia.com/provider/oauth2"
)

// A transaction travels in a context, so that what the OAuth library stores
// and what the service stores beside it are one change. There is one
// connection for changes: whatever runs inside a transaction must use conn.

type txKey struct{}

type txRoot struct {
	t     *sql.Tx
	done  bool
	names int
}

// transaction is a database transaction, or a savepoint in one.
type transaction struct {
	store     *Store
	root      *txRoot
	savepoint string
	done      bool
}

func (s *Store) current(ctx context.Context) *transaction {
	if t, _ := ctx.Value(txKey{}).(*transaction); t != nil && t.store == s && !t.root.done {
		return t
	}
	return nil
}

type conn interface {
	querier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// conn is the transaction that a context carries, or else the database.
func (s *Store) conn(ctx context.Context) conn {
	if t := s.current(ctx); t != nil {
		return t.root.t
	}
	return s.db
}

func (s *Store) begin(ctx context.Context) (context.Context, error) {
	if outer := s.current(ctx); outer != nil {
		outer.root.names++
		name := fmt.Sprintf("nested_%d", outer.root.names)
		if _, err := outer.root.t.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
			return ctx, err
		}
		return context.WithValue(ctx, txKey{}, &transaction{store: s, root: outer.root, savepoint: name}), nil
	}
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, txKey{}, &transaction{store: s, root: &txRoot{t: t}}), nil
}

func (s *Store) commit(ctx context.Context) error {
	t := s.current(ctx)
	if t == nil || t.done {
		return sql.ErrTxDone
	}
	t.done = true
	if t.savepoint != "" {
		_, err := t.root.t.ExecContext(ctx, "RELEASE "+t.savepoint)
		return err
	}
	t.root.done = true
	if err := t.root.t.Commit(); err != nil {
		return err
	}
	select {
	case s.audited <- struct{}{}:
	default:
	}
	return nil
}

// rollback does nothing after a commit.
func (s *Store) rollback(ctx context.Context) error {
	t := s.current(ctx)
	if t == nil || t.done {
		return nil
	}
	t.done = true
	if t.savepoint != "" {
		// The request may be what ended, and the transaction goes on.
		_, err := t.root.t.ExecContext(context.WithoutCancel(ctx), "ROLLBACK TO "+t.savepoint+"; RELEASE "+t.savepoint) //nolint:gosec // a name made above
		return err
	}
	t.root.done = true
	if err := t.root.t.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return nil
}

// InTx makes all that fn does with its context one change, which is undone if
// it returns an error. Inside another change it is a part of that one.
func (s *Store) InTx(ctx context.Context, fn func(context.Context) error) error {
	ctx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = s.rollback(ctx) }()
	if err := fn(ctx); err != nil {
		return err
	}
	return s.commit(ctx)
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.InTx(ctx, func(ctx context.Context) error { return fn(s.current(ctx).root.t) })
}

// BeginTX begins a transaction for the OAuth library.
func (o *OAuth) BeginTX(ctx context.Context) (context.Context, error) { return o.s.begin(ctx) }

// Commit ends a transaction that BeginTX began.
func (o *OAuth) Commit(ctx context.Context) error { return o.s.commit(ctx) }

// Rollback undoes a transaction that BeginTX began.
func (o *OAuth) Rollback(ctx context.Context) error { return o.s.rollback(ctx) }

// used records that something was used, and returns known if it already was.
func (s *Store) used(ctx context.Context, hash string, expires time.Time, known error) error {
	_, err := s.conn(ctx).ExecContext(ctx, `INSERT INTO used_assertions (hash, expires_at) VALUES (?,?)`, hash, millis(expires))
	if isUnique(err) {
		return known
	}
	return err
}

var errNotOffered = oauth2.ErrServerError.WithDebug("This server offers no such grant.")
