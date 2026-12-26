package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Reads are counted per object and UTC day in object_heat; tiering sums the
// days in its window.

// Day numbers UTC days, as object_heat.day keeps them.
func Day(t time.Time) int64 { return t.Unix() / 86400 }

// Read is how often one object was read on one day.
type Read struct {
	Bucket string
	Key    string
	Day    int64
	Count  int64
	LastAt int64 // unix ms
}

// AddReads adds counts for objects that still exist and moves their
// last_read_at forward, in one transaction. Callers pass reads in key order
// so concurrent transactions lock rows in the same order.
func (s *Store) AddReads(ctx context.Context, reads []Read) error {
	conflict := `ON CONFLICT (bucket, object_key, day) DO UPDATE SET read_count = object_heat.read_count + ?`
	if s.d == MySQL {
		conflict = `ON DUPLICATE KEY UPDATE read_count = object_heat.read_count + ?`
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range reads {
			if _, err := tx.ExecContext(ctx, `UPDATE objects SET last_read_at = ? WHERE bucket = ? AND object_key = ? AND last_read_at < ?`,
				r.LastAt, r.Bucket, r.Key, r.LastAt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO object_heat (bucket, object_key, day, read_count)
				SELECT o.bucket, o.object_key, ?, ? FROM objects o WHERE o.bucket = ? AND o.object_key = ? `+conflict,
				r.Day, r.Count, r.Bucket, r.Key, r.Count); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneReads forgets counts from before day.
func (s *Store) PruneReads(ctx context.Context, day int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM object_heat WHERE day < ?`, day)
	return err
}

// ColdFilter picks objects to demote.
type ColdFilter struct {
	CreatedBefore int64 // unix ms
	SinceDay      int64
	MaxReads      int64 // read fewer times than this since SinceDay
	// Objects read HotReads times or more since HotSince are left out: they
	// would only be promoted again.
	HotSince int64
	HotReads int64
}

var objectColsO = "o." + strings.ReplaceAll(objectCols, ", ", ", o.")

// ColdObjects lists objects on backend that match f, least read first and,
// among those, the longest untouched first. Empty objects free no space and
// are left out.
func (s *Store) ColdObjects(ctx context.Context, backend string, f ColdFilter, limit int) ([]*Object, error) {
	return s.queryObjects(ctx, `SELECT `+objectColsO+` FROM objects o LEFT JOIN (
			SELECT bucket, object_key, SUM(read_count) AS n, SUM(CASE WHEN day >= ? THEN read_count ELSE 0 END) AS hot
			FROM object_heat WHERE day >= ? GROUP BY bucket, object_key
		) h ON h.bucket = o.bucket AND h.object_key = o.object_key
		WHERE o.backend = ? AND o.size > 0 AND o.created_at < ? AND COALESCE(h.n, 0) < ? AND COALESCE(h.hot, 0) < ?
		ORDER BY COALESCE(h.n, 0), CASE WHEN o.last_read_at > o.created_at THEN o.last_read_at ELSE o.created_at END, o.bucket, o.object_key LIMIT ?`,
		f.HotSince, f.SinceDay, backend, f.CreatedBefore, f.MaxReads, f.HotReads, limit)
}

// HotObjects lists objects on backend read at least minReads times since
// sinceDay, most read first.
func (s *Store) HotObjects(ctx context.Context, backend string, sinceDay, minReads int64, limit int) ([]*Object, error) {
	return s.queryObjects(ctx, `SELECT `+objectColsO+` FROM objects o JOIN (
			SELECT bucket, object_key, SUM(read_count) AS n FROM object_heat WHERE day >= ? GROUP BY bucket, object_key
		) h ON h.bucket = o.bucket AND h.object_key = o.object_key
		WHERE o.backend = ? AND h.n >= ? ORDER BY h.n DESC, o.bucket, o.object_key LIMIT ?`,
		sinceDay, backend, minReads, limit)
}

// ObjectsOnAfter returns a page of the live objects on backend, in bucket and
// key order, after bucket/key.
func (s *Store) ObjectsOnAfter(ctx context.Context, backend, bucket, key string, limit int) ([]*Object, error) {
	return s.queryObjects(ctx, `SELECT `+objectCols+` FROM objects WHERE backend = ? AND (bucket > ? OR (bucket = ? AND object_key > ?))
		ORDER BY bucket, object_key LIMIT ?`, backend, bucket, bucket, key, limit)
}

func (s *Store) queryObjects(ctx context.Context, q string, args ...any) ([]*Object, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Object
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// PendingDeleteBytes is how much of backend's used_bytes is copies already
// queued for deletion.
func (s *Store) PendingDeleteBytes(ctx context.Context, backend string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM jobs WHERE backend = ? AND kind = ?`, backend, JobDelete).Scan(&n)
	return n, err
}

// Drain states.
const (
	DrainActive = "draining" // objects are being moved off
	DrainDone   = "drained"  // nothing points at the backend any more; still no new writes
)

// Drain is a backend being emptied. While its row exists, nothing new is
// stored there.
type Drain struct {
	Backend      string
	State        string
	MovedObjects int64
	MovedBytes   int64
	LastError    string // why the last pass left objects behind
	StartedAt    int64
	UpdatedAt    int64
}

// Drains returns every backend being emptied, by name.
func (s *Store) Drains(ctx context.Context) (map[string]Drain, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT backend, state, moved_objects, moved_bytes, last_error, started_at, updated_at FROM drains`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Drain{}
	for rows.Next() {
		var d Drain
		if err := rows.Scan(&d.Backend, &d.State, &d.MovedObjects, &d.MovedBytes, &d.LastError, &d.StartedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out[d.Backend] = d
	}
	return out, rows.Err()
}

// StartDrain marks backend as being emptied. One already marked keeps its
// progress.
func (s *Store) StartDrain(ctx context.Context, backend string) error {
	now := s.nowMs()
	return s.tx(ctx, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM drains WHERE backend = ?`+s.forUpdate(), backend).Scan(&state)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drains (backend, state, moved_objects, moved_bytes, last_error, started_at, updated_at) VALUES (?, ?, 0, 0, '', ?, ?)`,
			backend, DrainActive, now, now)
		return err
	})
}

// CancelDrain lets backend take new objects again. What has moved stays
// where it is.
func (s *Store) CancelDrain(ctx context.Context, backend string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM drains WHERE backend = ?`, backend)
	return err
}

// DrainMoved counts one object moved off backend.
func (s *Store) DrainMoved(ctx context.Context, backend string, bytes int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE drains SET moved_objects = moved_objects + 1, moved_bytes = moved_bytes + ?, updated_at = ? WHERE backend = ?`,
		bytes, s.nowMs(), backend)
	return err
}

// SetDrainState records how a pass over backend ended.
func (s *Store) SetDrainState(ctx context.Context, backend, state, lastError string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE drains SET state = ?, last_error = ?, updated_at = ? WHERE backend = ?`, state, lastError, s.nowMs(), backend)
	return err
}
