package store

import (
	"context"
	"database/sql"
	"time"
)

// The job queue lives in the same database as the objects, so the change
// that makes a copy garbage and the job that deletes it commit together.

const JobDelete = "delete"

// Job is one queued backend operation.
type Job struct {
	ID        int64
	Kind      string
	Backend   string
	Path      string
	Bytes     int64
	Attempts  int
	NextAt    int64
	LastError string
	CreatedAt int64
}

func enqueueDelete(ctx context.Context, tx *sql.Tx, s *Store, backend, path string, bytes int64) error {
	return enqueueDeleteIn(ctx, tx, s, backend, path, bytes, 0)
}

// enqueueDeleteIn queues path for deletion once wait has passed.
func enqueueDeleteIn(ctx context.Context, tx *sql.Tx, s *Store, backend, path string, bytes int64, wait time.Duration) error {
	now := s.nowMs()
	_, err := tx.ExecContext(ctx, `INSERT INTO jobs (kind, backend, path, bytes, attempts, next_at, last_error, created_at) VALUES (?, ?, ?, ?, 0, ?, '', ?)`,
		JobDelete, backend, path, bytes, now+wait.Milliseconds(), now)
	return err
}

// DueJobs returns up to limit jobs whose next_at has passed.
func (s *Store) DueJobs(ctx context.Context, limit int) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, backend, path, bytes, attempts, next_at, last_error, created_at FROM jobs WHERE next_at <= ? ORDER BY next_at, id LIMIT ?`, s.nowMs(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.Kind, &j.Backend, &j.Path, &j.Bytes, &j.Attempts, &j.NextAt, &j.LastError, &j.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// JobDone removes a finished delete job and releases its bytes.
func (s *Store) JobDone(ctx context.Context, j Job) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, j.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 && j.Kind == JobDelete {
			_, err = tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, j.Bytes, j.Backend)
		}
		return err
	})
}

// JobRetry records a failure and schedules the next attempt.
func (s *Store) JobRetry(ctx context.Context, j Job, msg string, nextAt int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET attempts = attempts + 1, last_error = ?, next_at = ? WHERE id = ?`, msg, nextAt, j.ID)
	return err
}

// JobDead moves a job that keeps failing to jobs_dead. Its bytes stay
// counted: they may still be sitting on the backend.
func (s *Store) JobDead(ctx context.Context, j Job, msg string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, j.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO jobs_dead (id, kind, backend, path, bytes, attempts, last_error, created_at, died_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			j.ID, j.Kind, j.Backend, j.Path, j.Bytes, j.Attempts+1, msg, j.CreatedAt, s.nowMs())
		return err
	})
}

// JobCounts returns how many jobs are queued and dead.
func (s *Store) JobCounts(ctx context.Context) (queued, dead int64, err error) {
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&queued); err != nil {
		return
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs_dead`).Scan(&dead)
	return
}
