package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// MigrationAdvisoryLockKey serializes migration and restore across processes.
//
// Orbital's advisory-lock keys share one numbering. The others live in
// internal/handler (5555100001 backup scheduler, …002 job admission,
// …003 reaper); keep new keys unique across BOTH packages.
const MigrationAdvisoryLockKey int64 = 5555100004

// DefaultMigrationLockTimeout bounds how long a process waits for another's
// migration to finish. Generous, because the holder may be migrating a large table.
const DefaultMigrationLockTimeout = 5 * time.Minute

// ErrMigrationLockTimeout is returned when the lock could not be acquired in
// time. Distinct so a caller can tell "someone else is migrating / a previous
// migration died holding the lock" apart from "the migration itself failed".
var ErrMigrationLockTimeout = errors.New("timed out waiting for the schema migration lock")

// WithMigrationLock runs fn while holding the migration advisory lock. One lock
// covers both stores and restore, so two migrations never overlap and a restore
// cannot drop the graph under one.
//
// It retries pg_try_advisory_lock rather than blocking: a blocking acquire waits
// on a dead holder's lingering connection until TCP keepalives fire (7200s on
// Linux), which presents as a silent hang. The lock is session-scoped on a
// dedicated connection, so closing it releases the lock even if the unlock fails.
func WithMigrationLock(ctx context.Context, rawDB *sql.DB, timeout time.Duration, logger *slog.Logger, fn func(context.Context) error) error {
	if timeout <= 0 {
		timeout = DefaultMigrationLockTimeout
	}
	conn, err := rawDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migration lock: acquire connection: %w", err)
	}
	defer conn.Close() //nolint:errcheck

	deadline := time.Now().Add(timeout)
	waited := false
	for attempt := 0; ; attempt++ {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", MigrationAdvisoryLockKey).Scan(&acquired); err != nil {
			return fmt.Errorf("migration lock: %w", err)
		}
		if acquired {
			break
		}
		if !waited {
			logger.Info("another process is migrating — waiting", "timeout", timeout.String())
			waited = true
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w after %s: another process may still be migrating, or a previous "+
				"migration died holding the lock. Check: SELECT * FROM pg_locks WHERE locktype='advisory'",
				ErrMigrationLockTimeout, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}

	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx),
			"SELECT pg_advisory_unlock($1)", MigrationAdvisoryLockKey); err != nil {
			logger.Warn("migration lock: explicit unlock failed, releasing with the connection", "err", err)
		}
	}()

	if waited {
		logger.Info("migration lock acquired after waiting")
	}
	return fn(ctx)
}

// BackfillApprovalDecisions copies every current approval into the append-only
// decision history, so requests reviewed before the history existed do not show
// an empty one. Each copy keeps its approval's id, so a second run inserts
// nothing. Decisions replaced before the history existed are not recoverable.
func BackfillApprovalDecisions(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) (int64, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO approval_decisions
			(id, approval_request_id, approver, decision, comment, approved_at_hash, approved_at_revision, created_at)
		SELECT id, approval_request_id, approver, decision, COALESCE(comment, ''), approved_at_hash, approved_at_revision, created_at
		FROM approvals
		ON CONFLICT (id) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// backoff grows the retry interval to a 1s ceiling. Short early so a fresh
// install at N replicas loses only milliseconds, not a whole interval.
func backoff(attempt int) time.Duration {
	d := time.Duration(1<<min(attempt, 6)) * 20 * time.Millisecond
	return min(d, time.Second)
}
