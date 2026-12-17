package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestTxTakesTheWriteLock checks that a change that reads before it writes
// still works when another process writes to the database in between.
func TestTxTakesTheWriteLock(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "fleetd.db")
	s, err := Open(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	// The other process, which does not wait for the lock.
	other, err := connect(p, 1, "", "busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	var otherErr error
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM logins`).Scan(&n); err != nil {
			return err
		}
		_, otherErr = other.ExecContext(ctx, `CREATE TABLE other (x)`)
		_, err := tx.ExecContext(ctx, `DELETE FROM logins`)
		return err
	})
	if err != nil {
		t.Fatalf("the change failed: %v", err)
	}
	if otherErr == nil {
		t.Error("the other process wrote during the change")
	}
}
