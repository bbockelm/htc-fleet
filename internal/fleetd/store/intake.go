package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// intakeQuery is one of the statements with which TakeActivity reads and
// writes.
type intakeQuery int

const (
	sqlIntakeHost intakeQuery = iota
	sqlStreamNext
	sqlSetStream
	sqlDropStreams
	sqlCovered
	sqlAround
	sqlAddInterval
	sqlSetStart
	sqlSetEnd
	sqlDropInterval
	sqlSource
	sqlSources
	sqlSetSource
	sqlHour
	sqlSetHour
	sqlDay
	sqlSetDay
	sqlAddUsage
	sqlUsage
	sqlOldestEnd
	sqlDropOldest
	sqlCover
	sqlAddJob
	sqlDropJobs
	nIntake
)

var intakeSQL = [nIntake]string{
	sqlIntakeHost: `SELECT state, owner, created_at, CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.cpus'), 0) AS INTEGER) ELSE 0 END,
		CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.gpus'), 0) AS INTEGER) ELSE 0 END,
		CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.gpu'), '') AS TEXT) ELSE '' END
		FROM hosts WHERE id = ?`,

	sqlStreamNext: `SELECT next FROM activity_streams WHERE host_id = ? AND stream = ?`,
	sqlSetStream: `INSERT INTO activity_streams (host_id, stream, next, used_at) VALUES (?,?,?,?)
		ON CONFLICT (host_id, stream) DO UPDATE SET next = excluded.next, used_at = excluded.used_at`,
	sqlDropStreams: `DELETE FROM activity_streams WHERE host_id = ?1 AND stream NOT IN
		(SELECT stream FROM activity_streams WHERE host_id = ?1 ORDER BY used_at DESC, stream = ?2 DESC LIMIT ?3)`,

	sqlAround:       intervalsAround,
	sqlAddInterval:  `INSERT INTO activity_intervals (host_id, start_ms, end_ms, state, why) VALUES (?,?,?,?,?)`,
	sqlSetStart:     `UPDATE activity_intervals SET start_ms = ? WHERE host_id = ? AND start_ms = ?`,
	sqlSetEnd:       `UPDATE activity_intervals SET end_ms = ? WHERE host_id = ? AND start_ms = ?`,
	sqlDropInterval: `DELETE FROM activity_intervals WHERE host_id = ? AND start_ms = ?`,

	sqlSource:    `SELECT ` + castColumns(countColumns) + ` FROM activity_sources WHERE host_id = ? AND hour_ms = ? AND source = ?`,
	sqlSources:   `SELECT COUNT(*) FROM activity_sources WHERE host_id = ? AND hour_ms = ?`,
	sqlSetSource: upsert("activity_sources", []string{"host_id", "hour_ms", "source"}, countColumns),
	sqlHour:      `SELECT ` + castColumns(sumColumns) + ` FROM activity_hourly WHERE host_id = ? AND hour_ms = ?`,
	sqlSetHour:   upsert("activity_hourly", []string{"host_id", "hour_ms"}, sumColumns),
	sqlDay:       `SELECT ` + castColumns(sumColumns) + ` FROM activity_daily WHERE host_id = ? AND day_ms = ?`,
	sqlSetDay:    upsert("activity_daily", []string{"host_id", "day_ms"}, slices.Concat(sumColumns, []string{"owner"})),

	sqlCovered: `SELECT covered_to FROM activity_usage WHERE host_id = ?`,
	sqlAddUsage: `INSERT INTO activity_usage (host_id, intervals) VALUES (?,?)
		ON CONFLICT (host_id) DO UPDATE SET intervals = intervals + excluded.intervals`,
	sqlUsage:     `SELECT intervals FROM activity_usage WHERE host_id = ?`,
	sqlOldestEnd: `SELECT MAX(end_ms) FROM (SELECT end_ms FROM activity_intervals WHERE host_id = ? ORDER BY start_ms LIMIT ?)`,
	sqlDropOldest: `DELETE FROM activity_intervals WHERE host_id = ?1 AND start_ms IN
		(SELECT start_ms FROM activity_intervals WHERE host_id = ?1 ORDER BY start_ms LIMIT ?2)`,
	sqlCover: `UPDATE activity_usage SET intervals = MAX(intervals - ?, 0), covered_to = MAX(covered_to, ?) WHERE host_id = ?`,

	sqlAddJob: `INSERT INTO activity_jobs (host_id, end_ms, ap, job_id, start_ms, project, ended) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT DO NOTHING`,
	sqlDropJobs: `DELETE FROM activity_jobs WHERE host_id = ?1 AND end_ms < (SELECT end_ms FROM activity_jobs
		WHERE host_id = ?1 ORDER BY end_ms DESC LIMIT 1 OFFSET ?2)`,
}

// upsert writes a row, replacing values of the one with the same keys.
func upsert(table string, keys, values []string) string {
	columns := slices.Concat(keys, values)
	return `INSERT INTO ` + table + ` (` + strings.Join(columns, ", ") + `) VALUES (?` + strings.Repeat(",?", len(columns)-1) +
		`) ON CONFLICT (` + strings.Join(keys, ", ") + `) DO UPDATE SET ` + setColumns(values)
}

// intakeStatements are the statements of intakeSQL, prepared once on the
// connection for changes.
type intakeStatements [nIntake]*sql.Stmt

func prepareIntake(ctx context.Context, db *sql.DB) (*intakeStatements, error) {
	out := &intakeStatements{}
	for i, q := range intakeSQL {
		var err error
		if out[i], err = db.PrepareContext(ctx, q); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// intakeTx are the statements in a transaction.
type intakeTx struct {
	t     *sql.Tx
	kept  *intakeStatements
	bound intakeStatements
}

func (x *intakeTx) stmt(ctx context.Context, q intakeQuery) *sql.Stmt {
	if x.bound[q] == nil {
		x.bound[q] = x.t.StmtContext(ctx, x.kept[q])
	}
	return x.bound[q]
}

func (x *intakeTx) row(ctx context.Context, q intakeQuery, args ...any) *sql.Row {
	return x.stmt(ctx, q).QueryRowContext(ctx, args...)
}

func (x *intakeTx) exec(ctx context.Context, q intakeQuery, args ...any) error {
	_, err := x.stmt(ctx, q).ExecContext(ctx, args...)
	return err
}
