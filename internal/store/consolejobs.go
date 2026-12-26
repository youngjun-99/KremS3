package store

import (
	"context"
	"database/sql"
	"errors"
)

// Read-mostly views of the job queue and of multipart uploads for the admin
// console, plus the two things an operator may do to a dead job.

// JobRecord is a queued or dead job. DiedAt is 0 unless the job is dead,
// and NextAt is 0 when it is.
type JobRecord struct {
	Job
	DiedAt int64
}

// ListJobs returns a page of queued jobs (soonest first) or dead ones (most
// recent death first), and how many there are in all.
func (s *Store) ListJobs(ctx context.Context, dead bool, limit, offset int) ([]JobRecord, int64, error) {
	countQ := `SELECT COUNT(*) FROM jobs`
	q := `SELECT id, kind, backend, path, bytes, attempts, next_at, last_error, created_at, 0 FROM jobs ORDER BY next_at, id LIMIT ? OFFSET ?`
	if dead {
		countQ = `SELECT COUNT(*) FROM jobs_dead`
		q = `SELECT id, kind, backend, path, bytes, attempts, 0, last_error, created_at, died_at FROM jobs_dead ORDER BY died_at DESC, id DESC LIMIT ? OFFSET ?`
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, countQ).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []JobRecord{}
	for rows.Next() {
		var j JobRecord
		if err := rows.Scan(&j.ID, &j.Kind, &j.Backend, &j.Path, &j.Bytes, &j.Attempts, &j.NextAt, &j.LastError, &j.CreatedAt, &j.DiedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, j)
	}
	return out, total, rows.Err()
}

func deadJobForUpdate(ctx context.Context, tx *sql.Tx, s *Store, id int64) (*Job, error) {
	var j Job
	err := tx.QueryRowContext(ctx, `SELECT id, kind, backend, path, bytes, attempts, last_error, created_at FROM jobs_dead WHERE id = ?`+s.forUpdate(), id).
		Scan(&j.ID, &j.Kind, &j.Backend, &j.Path, &j.Bytes, &j.Attempts, &j.LastError, &j.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &j, err
}

// RetryDeadJob puts a dead job back in the queue under its old id, with no
// attempts and due now. Its bytes were never released, so nothing else
// changes.
func (s *Store) RetryDeadJob(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		j, err := deadJobForUpdate(ctx, tx, s, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs_dead WHERE id = ?`, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO jobs (id, kind, backend, path, bytes, attempts, next_at, last_error, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?)`,
			j.ID, j.Kind, j.Backend, j.Path, j.Bytes, s.nowMs(), j.LastError, j.CreatedAt)
		return err
	})
}

// DiscardDeadJob forgets a dead job without touching the backend. Its bytes
// stay counted in used_bytes (the copy may still be there) until
// `krems3 sync -apply` recomputes them. It is meant for copies that are
// already gone: sync reports a leftover krems3 copy of a key the database no
// longer has as lost and -apply restores it, so discarding the delete job of
// a copy that still exists brings the deleted object back. A dead
// abort-upload job takes its upload record with it, since nothing would
// ever finish that upload otherwise.
func (s *Store) DiscardDeadJob(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		j, err := deadJobForUpdate(ctx, tx, s, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs_dead WHERE id = ?`, id); err != nil {
			return err
		}
		if j.Kind != JobAbortUpload {
			return nil
		}
		for _, q := range []string{`DELETE FROM multipart_parts WHERE upload_id = ?`, `DELETE FROM multipart_uploads WHERE upload_id = ? AND state = '` + UploadAborting + `'`} {
			if _, err := tx.ExecContext(ctx, q, j.Path); err != nil {
				return err
			}
		}
		return nil
	})
}

// UploadSummary is an active multipart upload with what has arrived so far.
type UploadSummary struct {
	*Upload
	Parts int
	Bytes int64
}

// scanWith appends extra destinations to every Scan, so a row scanner for
// one table's columns can also read a few computed ones after them.
type scanWith struct {
	r     scanner
	extra []any
}

func (w scanWith) Scan(dest ...any) error { return w.r.Scan(append(dest, w.extra...)...) }

// ActiveUploads lists active multipart uploads, oldest first, in bucket (or
// every bucket when it is empty).
func (s *Store) ActiveUploads(ctx context.Context, bucket string, limit int) ([]UploadSummary, error) {
	q := `SELECT ` + uploadCols + `, COALESCE(p.part_count, 0), COALESCE(p.part_bytes, 0) FROM multipart_uploads
		LEFT JOIN (SELECT upload_id, COUNT(*) AS part_count, SUM(size) AS part_bytes FROM multipart_parts GROUP BY upload_id) p USING (upload_id)
		WHERE state = ?`
	args := []any{UploadActive}
	if bucket != "" {
		q += ` AND bucket = ?`
		args = append(args, bucket)
	}
	q += ` ORDER BY created_at, upload_id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UploadSummary{}
	for rows.Next() {
		var us UploadSummary
		u, err := scanUpload(scanWith{rows, []any{&us.Parts, &us.Bytes}})
		if err != nil {
			return nil, err
		}
		us.Upload = u
		out = append(out, us)
	}
	return out, rows.Err()
}

// UploadTotals counts active multipart uploads and the part bytes they hold.
func (s *Store) UploadTotals(ctx context.Context) (n, bytes int64, err error) {
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM multipart_uploads WHERE state = ?`, UploadActive).Scan(&n); err != nil {
		return
	}
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(p.size), 0) FROM multipart_parts p JOIN multipart_uploads u ON u.upload_id = p.upload_id WHERE u.state = ?`, UploadActive).Scan(&bytes)
	return
}
