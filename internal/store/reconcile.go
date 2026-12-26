package store

import (
	"context"
	"database/sql"
)

// Reconciliation helpers for `krems3 sync`, which compares what backends
// hold with what the database says.

// Reference kinds returned by ReferencedPaths.
const (
	RefObject = "object"
	RefIntent = "intent"
	RefJob    = "job"
	RefUpload = "upload"
)

// ReferencedPaths maps every path on backend that krems3 accounts for to why.
func (s *Store) ReferencedPaths(ctx context.Context, backend string) (map[string]string, error) {
	out := map[string]string{}
	for _, q := range []struct{ kind, sql string }{
		{RefObject, `SELECT path FROM objects WHERE backend = ?`},
		{RefIntent, `SELECT path FROM intents WHERE backend = ?`},
		{RefJob, `SELECT path FROM jobs WHERE backend = ? AND kind = 'delete'`},
		{RefJob, `SELECT path FROM jobs_dead WHERE backend = ? AND kind = 'delete'`},
		{RefUpload, `SELECT path FROM multipart_uploads WHERE backend = ?`},
	} {
		rows, err := s.db.QueryContext(ctx, q.sql, backend)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return nil, err
			}
			if _, seen := out[p]; !seen {
				out[p] = q.kind
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ObjectsOn returns every live object stored on backend.
func (s *Store) ObjectsOn(ctx context.Context, backend string) ([]*Object, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+objectCols+` FROM objects WHERE backend = ? ORDER BY bucket, object_key`, backend)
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

// ImportObject adds an object found on a backend that the database had lost.
// It does nothing (and returns false) if the key exists by now or the path
// has been queued for deletion meanwhile.
func (s *Store) ImportObject(ctx context.Context, obj *Object) (bool, error) {
	imported := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := getForUpdate(ctx, tx, s, obj.Bucket, obj.Key)
		if err != nil || cur != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE backend = ? AND path = ?`, obj.Backend, obj.Path).Scan(&n); err != nil || n > 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes + ? WHERE name = ?`, obj.Size, obj.Backend); err != nil {
			return err
		}
		if _, err := putObjectTx(ctx, tx, s, obj); err != nil {
			return err
		}
		imported = true
		return nil
	})
	return imported, err
}

// RecomputeUsed rebuilds used_bytes for every backend from what the database
// accounts for, and returns the old and new values.
func (s *Store) RecomputeUsed(ctx context.Context) (before, after map[string]int64, err error) {
	before, after = map[string]int64{}, map[string]int64{}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name, used_bytes FROM backend_state`+s.forUpdate())
		if err != nil {
			return err
		}
		for rows.Next() {
			var n string
			var b int64
			if err := rows.Scan(&n, &b); err != nil {
				rows.Close()
				return err
			}
			before[n] = b
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for name := range before {
			var total int64
			err := tx.QueryRowContext(ctx, `SELECT
				(SELECT COALESCE(SUM(size), 0) FROM objects WHERE backend = ?) +
				(SELECT COALESCE(SUM(bytes), 0) FROM intents WHERE backend = ?) +
				(SELECT COALESCE(SUM(bytes), 0) FROM jobs WHERE backend = ?) +
				(SELECT COALESCE(SUM(bytes), 0) FROM jobs_dead WHERE backend = ?) +
				(SELECT COALESCE(SUM(p.size), 0) FROM multipart_parts p JOIN multipart_uploads u ON u.upload_id = p.upload_id WHERE u.backend = ?) +
				(SELECT COALESCE(SUM(reserved_bytes), 0) FROM multipart_uploads WHERE backend = ?)`,
				name, name, name, name, name, name).Scan(&total)
			if err != nil {
				return err
			}
			after[name] = total
			if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = ? WHERE name = ?`, total, name); err != nil {
				return err
			}
		}
		return nil
	})
	return before, after, err
}
