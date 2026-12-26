package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Multipart uploads pass straight through to one backend's own multipart
// API; krems3 records the upload and its parts so it can list them without
// asking the backend, map the part ETags it showed the client to the
// backend's, and account for the bytes parts occupy.
//
// Part bytes are counted in used_bytes from the moment a part is reserved.
// Completing turns the listed parts into the object and releases the rest;
// aborting releases them all once the backend has discarded them.
//
// A client may announce an upload's total size (a size hint). That many
// bytes are then reserved when the upload starts and kept on its row
// (reserved_bytes, counted in used_bytes): parts take their room from it
// first, a part replaced under the same number gives its bytes back (up to
// the hint), and whatever is left is released when the upload completes or
// is aborted. Nothing has been sent against what is left, so releasing it
// never under-counts.

const (
	UploadActive   = "active"
	UploadAborting = "aborting"

	JobAbortUpload = "abort-upload" // Job.Path holds the krems3 upload id
)

var ErrNoSuchUpload = errors.New("store: no such upload")

type Upload struct {
	ID              string
	Bucket          string
	Key             string
	Backend         string
	Path            string
	BackendUploadID string
	ContentType     string
	Meta            map[string]string
	State           string
	CreatedAt       int64
	HintBytes       int64 // total size the client announced (x-amz-meta-krems3-size); 0 if none
	ReservedBytes   int64 // what is left of the reservation HintBytes made, for parts still to come
}

type Part struct {
	Number      int
	Size        int64
	ETag        string // md5 hex shown to the client
	BackendETag string // what the backend wants back on completion
	UpdatedAt   int64
}

const uploadCols = `upload_id, bucket, object_key, backend, path, backend_upload_id, content_type, meta, state, created_at, hint_bytes, reserved_bytes`

func scanUpload(r scanner) (*Upload, error) {
	var u Upload
	var meta string
	if err := r.Scan(&u.ID, &u.Bucket, &u.Key, &u.Backend, &u.Path, &u.BackendUploadID, &u.ContentType, &meta, &u.State, &u.CreatedAt, &u.HintBytes, &u.ReservedBytes); err != nil {
		return nil, err
	}
	u.Meta = map[string]string{}
	if meta != "" && meta != "{}" {
		if err := json.Unmarshal([]byte(meta), &u.Meta); err != nil {
			return nil, err
		}
	}
	return &u, nil
}

// CreateUpload records a multipart upload the backend has started. An upload
// with HintBytes set takes over, in the same transaction, the reservation
// Reserve made for it under its own ID (kind IntentUpload); that becomes
// u.ReservedBytes.
func (s *Store) CreateUpload(ctx context.Context, u *Upload) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		u.ReservedBytes = 0
		if u.HintBytes > 0 {
			in, err := intentForUpdate(ctx, tx, s, u.ID)
			if err != nil {
				return err
			}
			if in.Kind != IntentUpload || in.Backend != u.Backend {
				return fmt.Errorf("store: intent %s is not upload %s's reservation", in.ID, u.ID)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
				return err
			}
			u.ReservedBytes = in.Bytes
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO multipart_uploads (`+uploadCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			u.ID, u.Bucket, u.Key, u.Backend, u.Path, u.BackendUploadID, u.ContentType, metaJSON(u.Meta), UploadActive, u.CreatedAt, u.HintBytes, u.ReservedBytes)
		return err
	})
}

// ReservePart claims room for a part of u, failing with ErrNoSpace (and
// changing nothing) if it does not fit. A part of an upload with a size hint
// takes what it can from the upload's reservation, and only the rest from
// the backend's free space; every other part is reserved like any upload.
func (s *Store) ReservePart(ctx context.Context, id string, u *Upload, quota, bytes int64) error {
	if u.HintBytes == 0 {
		return s.Reserve(ctx, id, u.Backend, quota, bytes, u.Path, IntentPart)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := uploadForUpdate(ctx, tx, s, u.ID)
		var take int64
		switch {
		case errors.Is(err, ErrNoSuchUpload):
			// Completed or aborted meanwhile: its reservation is gone.
		case err != nil:
			return err
		case cur.State == UploadActive:
			take = min(bytes, cur.ReservedBytes)
		}
		if bytes > take {
			if err := claimTx(ctx, tx, s, u.Backend, quota, bytes-take); err != nil {
				return err
			}
		}
		if take > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE multipart_uploads SET reserved_bytes = reserved_bytes - ? WHERE upload_id = ?`, take, u.ID); err != nil {
				return err
			}
		}
		return insertIntent(ctx, tx, s, &Intent{ID: id, Backend: u.Backend, Path: u.Path, Bytes: bytes, Kind: IntentPart, UploadID: u.ID, UploadBytes: take})
	})
}

// refundTx gives up to n bytes, already counted in used_bytes, back to u's
// reservation while u is active (never past its hint), and returns how many
// it took; the caller releases the rest.
func refundTx(ctx context.Context, tx *sql.Tx, u *Upload, n int64) (int64, error) {
	if u == nil || u.State != UploadActive {
		return 0, nil
	}
	back := min(n, u.HintBytes-u.ReservedBytes)
	if back <= 0 {
		return 0, nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE multipart_uploads SET reserved_bytes = reserved_bytes + ? WHERE upload_id = ?`, back, u.ID)
	return back, err
}

// GetUpload returns an active upload for bucket/key.
func (s *Store) GetUpload(ctx context.Context, id, bucket, key string) (*Upload, error) {
	u, err := scanUpload(s.db.QueryRowContext(ctx, `SELECT `+uploadCols+` FROM multipart_uploads WHERE upload_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (u.State != UploadActive || u.Bucket != bucket || u.Key != key)) {
		return nil, ErrNoSuchUpload
	}
	return u, err
}

func uploadForUpdate(ctx context.Context, tx *sql.Tx, s *Store, id string) (*Upload, error) {
	u, err := scanUpload(tx.QueryRowContext(ctx, `SELECT `+uploadCols+` FROM multipart_uploads WHERE upload_id = ?`+s.forUpdate(), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchUpload
	}
	return u, err
}

// Parts returns an upload's parts with numbers above after, in order.
func (s *Store) Parts(ctx context.Context, id string, after, limit int) ([]Part, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT part_number, size, etag, backend_etag, updated_at FROM multipart_parts WHERE upload_id = ? AND part_number > ? ORDER BY part_number LIMIT ?`, id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		if err := rows.Scan(&p.Number, &p.Size, &p.ETag, &p.BackendETag, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PutPart records an uploaded part, consuming the intent that reserved its
// space. A part uploaded again under the same number replaces the old one
// on the backend, so the old size is released, or for an upload with a size
// hint given back to its reservation (the client still has to send that
// much: typically the part was retried).
func (s *Store) PutPart(ctx context.Context, intentID, uploadID string, p Part) error {
	gone := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		in, err := intentForUpdate(ctx, tx, s, intentID)
		if err != nil {
			return err
		}
		u, err := uploadForUpdate(ctx, tx, s, uploadID)
		if err != nil || u.State != UploadActive {
			// Aborted meanwhile: the backend discards the part, so the
			// reservation can simply be released.
			if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
				return err
			}
			gone = true
			_, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, in.Bytes, in.Backend)
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
			return err
		}
		var old int64
		err = tx.QueryRowContext(ctx, `SELECT size FROM multipart_parts WHERE upload_id = ? AND part_number = ?`+s.forUpdate(), uploadID, p.Number).Scan(&old)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO multipart_parts (upload_id, part_number, size, etag, backend_etag, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
				uploadID, p.Number, p.Size, p.ETag, p.BackendETag, p.UpdatedAt)
			return err
		case err != nil:
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE multipart_parts SET size = ?, etag = ?, backend_etag = ?, updated_at = ? WHERE upload_id = ? AND part_number = ?`,
			p.Size, p.ETag, p.BackendETag, p.UpdatedAt, uploadID, p.Number); err != nil {
			return err
		}
		back, err := refundTx(ctx, tx, u, old)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, old-back, u.Backend)
		return err
	})
	if err == nil && gone {
		return ErrNoSuchUpload
	}
	return err
}

// CompleteUpload turns an upload into the live object: listed parts become
// obj, unlisted ones and what is left of the upload's reservation are
// released, and a replaced copy is queued for deletion.
func (s *Store) CompleteUpload(ctx context.Context, uploadID string, listed []int, obj *Object) (*Object, error) {
	var replaced *Object
	err := s.tx(ctx, func(tx *sql.Tx) error {
		u, err := uploadForUpdate(ctx, tx, s, uploadID)
		if err != nil {
			return err
		}
		if u.State != UploadActive {
			return ErrNoSuchUpload
		}
		keep := map[int]bool{}
		for _, n := range listed {
			keep[n] = true
		}
		rows, err := tx.QueryContext(ctx, `SELECT part_number, size FROM multipart_parts WHERE upload_id = ?`, uploadID)
		if err != nil {
			return err
		}
		var unlisted int64
		for rows.Next() {
			var n int
			var sz int64
			if err := rows.Scan(&n, &sz); err != nil {
				rows.Close()
				return err
			}
			if !keep[n] {
				unlisted += sz
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if release := unlisted + u.ReservedBytes; release > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, release, u.Backend); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM multipart_parts WHERE upload_id = ?`, uploadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM multipart_uploads WHERE upload_id = ?`, uploadID); err != nil {
			return err
		}
		replaced, err = putObjectTx(ctx, tx, s, obj)
		return err
	})
	return replaced, err
}

// AbortUpload marks an upload as aborting and queues the backend abort; its
// part bytes stay counted until the backend has discarded them. What is left
// of its reservation was never sent anywhere and is released right away.
func (s *Store) AbortUpload(ctx context.Context, uploadID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		u, err := uploadForUpdate(ctx, tx, s, uploadID)
		if err != nil {
			return err
		}
		if u.State != UploadActive {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE multipart_uploads SET state = ?, reserved_bytes = 0 WHERE upload_id = ?`, UploadAborting, uploadID); err != nil {
			return err
		}
		if u.ReservedBytes > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, u.ReservedBytes, u.Backend); err != nil {
				return err
			}
		}
		now := s.nowMs()
		_, err = tx.ExecContext(ctx, `INSERT INTO jobs (kind, backend, path, bytes, attempts, next_at, last_error, created_at) VALUES (?, ?, ?, 0, 0, ?, '', ?)`,
			JobAbortUpload, u.Backend, uploadID, now, now)
		return err
	})
}

// UploadByID returns an upload in any state (for the job worker).
func (s *Store) UploadByID(ctx context.Context, id string) (*Upload, error) {
	u, err := scanUpload(s.db.QueryRowContext(ctx, `SELECT `+uploadCols+` FROM multipart_uploads WHERE upload_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchUpload
	}
	return u, err
}

// FinishAbort removes an aborted upload once the backend has discarded it,
// releasing its part bytes, and marks the job done.
func (s *Store) FinishAbort(ctx context.Context, j Job) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		// The upload row first, like every other transaction that touches
		// both it and backend_state.
		u, err := uploadForUpdate(ctx, tx, s, j.Path)
		if err != nil && !errors.Is(err, ErrNoSuchUpload) {
			return err
		}
		var total int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM multipart_parts WHERE upload_id = ?`, j.Path).Scan(&total); err != nil {
			return err
		}
		if u != nil {
			total += u.ReservedBytes // AbortUpload already released it; nothing is left normally
		}
		if total > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, total, j.Backend); err != nil {
				return err
			}
		}
		for _, q := range []string{`DELETE FROM multipart_parts WHERE upload_id = ?`, `DELETE FROM multipart_uploads WHERE upload_id = ?`} {
			if _, err := tx.ExecContext(ctx, q, j.Path); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, j.ID)
		return err
	})
}

// ListUploads returns active uploads in bucket, ordered by key then id.
func (s *Store) ListUploads(ctx context.Context, bucket, prefix, keyMarker, idMarker string, limit int) ([]*Upload, error) {
	q := `SELECT ` + uploadCols + ` FROM multipart_uploads WHERE bucket = ? AND state = ?`
	args := []any{bucket, UploadActive}
	if prefix != "" {
		q += ` AND object_key >= ?`
		args = append(args, prefix)
		if upper, ok := PrefixEnd(prefix); ok {
			q += ` AND object_key < ?`
			args = append(args, upper)
		}
	}
	if keyMarker != "" {
		if idMarker != "" {
			q += ` AND (object_key > ? OR (object_key = ? AND upload_id > ?))`
			args = append(args, keyMarker, keyMarker, idMarker)
		} else {
			q += ` AND object_key > ?`
			args = append(args, keyMarker)
		}
	}
	q += ` ORDER BY object_key, upload_id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// StaleUploads lists active uploads started before cutoff (unix ms).
func (s *Store) StaleUploads(ctx context.Context, cutoff int64, limit int) ([]*Upload, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+uploadCols+` FROM multipart_uploads WHERE state = ? AND created_at < ? ORDER BY created_at LIMIT ?`, UploadActive, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
