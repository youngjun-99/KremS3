package store

import (
	"context"
	"database/sql"
	"errors"
)

// BackendRecord is a backend as the database keeps it. Settings is JSON the
// caller owns; Secret is already sealed.
type BackendRecord struct {
	Name      string
	Position  int
	Settings  string
	Secret    string
	CreatedAt int64
	UpdatedAt int64
}

const backendCols = `name, position, settings, secret, created_at, updated_at`

func scanBackend(r scanner) (*BackendRecord, error) {
	var b BackendRecord
	err := r.Scan(&b.Name, &b.Position, &b.Settings, &b.Secret, &b.CreatedAt, &b.UpdatedAt)
	return &b, err
}

// ListBackendRecords returns every backend in position order.
func (s *Store) ListBackendRecords(ctx context.Context) ([]*BackendRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+backendCols+` FROM backends ORDER BY position, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BackendRecord
	for rows.Next() {
		b, err := scanBackend(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetBackendRecord returns one backend or ErrNotFound.
func (s *Store) GetBackendRecord(ctx context.Context, name string) (*BackendRecord, error) {
	b, err := scanBackend(s.db.QueryRowContext(ctx, `SELECT `+backendCols+` FROM backends WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// CreateBackendRecord adds b after every other backend and creates its
// accounting row. A taken name fails with ErrConflict.
func (s *Store) CreateBackendRecord(ctx context.Context, b *BackendRecord) error {
	now := s.nowMs()
	ins := `INSERT OR IGNORE INTO backend_state (name, used_bytes) VALUES (?, 0)`
	if s.d == MySQL {
		ins = `INSERT IGNORE INTO backend_state (name, used_bytes) VALUES (?, 0)`
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM backends WHERE name = ?`, b.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrConflict
		}
		var pos sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(position) FROM backends`).Scan(&pos); err != nil {
			return err
		}
		b.Position = int(pos.Int64) + 1
		b.CreatedAt, b.UpdatedAt = now, now
		if _, err := tx.ExecContext(ctx, `INSERT INTO backends (`+backendCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
			b.Name, b.Position, b.Settings, b.Secret, b.CreatedAt, b.UpdatedAt); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, ins, b.Name)
		return err
	})
}

// UpdateBackendRecord replaces a backend's settings, and its secret when
// secret is not empty.
func (s *Store) UpdateBackendRecord(ctx context.Context, name, settings, secret string) error {
	q, args := `UPDATE backends SET settings = ?, updated_at = ? WHERE name = ?`, []any{settings, s.nowMs(), name}
	if secret != "" {
		q, args = `UPDATE backends SET settings = ?, secret = ?, updated_at = ? WHERE name = ?`, []any{settings, secret, s.nowMs(), name}
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// MySQL reports 0 for an update that changes nothing; tell the two apart.
		if _, err := s.GetBackendRecord(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// BackendUse counts what still points at a backend.
type BackendUse struct {
	Objects, Uploads, Intents, Jobs int64
}

// InUse reports whether anything still points at the backend.
func (u BackendUse) InUse() bool { return u.Objects+u.Uploads+u.Intents+u.Jobs > 0 }

// BackendUsage counts the objects, unfinished uploads, reservations and
// queued or dead jobs that name backend.
func (s *Store) BackendUsage(ctx context.Context, name string) (BackendUse, error) {
	var u BackendUse
	for _, q := range []struct {
		sql string
		dst *int64
	}{
		{`SELECT COUNT(*) FROM objects WHERE backend = ?`, &u.Objects},
		{`SELECT COUNT(*) FROM multipart_uploads WHERE backend = ?`, &u.Uploads},
		{`SELECT COUNT(*) FROM intents WHERE backend = ?`, &u.Intents},
		{`SELECT (SELECT COUNT(*) FROM jobs WHERE backend = ?) + (SELECT COUNT(*) FROM jobs_dead WHERE backend = ?)`, &u.Jobs},
	} {
		args := []any{name}
		if q.dst == &u.Jobs {
			args = append(args, name)
		}
		if err := s.db.QueryRowContext(ctx, q.sql, args...).Scan(q.dst); err != nil {
			return u, err
		}
	}
	return u, nil
}

// DeleteBackendRecord removes a backend that nothing points at any more,
// with its accounting row. Its usage counters stay: the provider still
// counts this month's requests if the same bucket is added back under the
// same name. ErrInUse means something still points at it; ErrNotFound that
// there is no such backend.
func (s *Store) DeleteBackendRecord(ctx context.Context, name string) error {
	if _, err := s.GetBackendRecord(ctx, name); err != nil {
		return err
	}
	u, err := s.BackendUsage(ctx, name)
	if err != nil {
		return err
	}
	if u.InUse() {
		return ErrInUse
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM backends WHERE name = ?`,
			`DELETE FROM backend_state WHERE name = ?`,
			`DELETE FROM drains WHERE backend = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// ErrInUse means a backend still holds objects, uploads or jobs.
var ErrInUse = errors.New("store: backend still in use")
