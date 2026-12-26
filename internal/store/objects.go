package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Object is one live key and the copy that serves it.
type Object struct {
	Bucket      string
	Key         string
	Backend     string
	Path        string
	Size        int64
	ETag        string // hex, unquoted
	SHA256      string
	ContentType string
	Meta        map[string]string // canonical header name -> value
	CreatedAt   int64             // unix ms
	UpdatedAt   int64             // unix ms; S3 LastModified
	LastReadAt  int64
}

const objectCols = `bucket, object_key, backend, path, size, etag, sha256, content_type, meta, created_at, updated_at, last_read_at`

type scanner interface{ Scan(...any) error }

func scanObject(r scanner) (*Object, error) {
	var o Object
	var meta string
	if err := r.Scan(&o.Bucket, &o.Key, &o.Backend, &o.Path, &o.Size, &o.ETag, &o.SHA256, &o.ContentType, &meta, &o.CreatedAt, &o.UpdatedAt, &o.LastReadAt); err != nil {
		return nil, err
	}
	if meta != "" {
		if err := json.Unmarshal([]byte(meta), &o.Meta); err != nil {
			return nil, fmt.Errorf("store: object meta: %w", err)
		}
	}
	return &o, nil
}

func metaJSON(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// Get returns the live object for bucket/key.
func (s *Store) Get(ctx context.Context, bucket, key string) (*Object, error) {
	o, err := scanObject(s.db.QueryRowContext(ctx, `SELECT `+objectCols+` FROM objects WHERE bucket = ? AND object_key = ?`, bucket, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

func getForUpdate(ctx context.Context, tx *sql.Tx, s *Store, bucket, key string) (*Object, error) {
	o, err := scanObject(tx.QueryRowContext(ctx, `SELECT `+objectCols+` FROM objects WHERE bucket = ? AND object_key = ?`+s.forUpdate(), bucket, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return o, err
}

// ListOptions selects a page of keys in byte order.
type ListOptions struct {
	Bucket    string
	Prefix    string
	Start     string // resume point
	Inclusive bool   // whether Start itself may be returned
	Limit     int
}

// List returns objects with keys starting with Prefix, after Start.
func (s *Store) List(ctx context.Context, o ListOptions) ([]*Object, error) {
	q := `SELECT ` + objectCols + ` FROM objects WHERE bucket = ?`
	args := []any{o.Bucket}
	if o.Prefix != "" {
		q += ` AND object_key >= ?`
		args = append(args, o.Prefix)
		if upper, ok := PrefixEnd(o.Prefix); ok {
			q += ` AND object_key < ?`
			args = append(args, upper)
		}
	}
	if o.Start != "" {
		if o.Inclusive {
			q += ` AND object_key >= ?`
		} else {
			q += ` AND object_key > ?`
		}
		args = append(args, o.Start)
	}
	q += ` ORDER BY object_key LIMIT ?`
	args = append(args, o.Limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Object
	for rows.Next() {
		obj, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, rows.Err()
}

// PrefixEnd returns the smallest string greater than every string with the
// given prefix. ok is false when no such string exists (all 0xff bytes).
func PrefixEnd(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

// Commit makes obj the live copy of its key, consuming intent. The copy obj
// replaces, if any, is queued for deletion and returned.
func (s *Store) Commit(ctx context.Context, intentID string, obj *Object) (*Object, error) {
	var replaced *Object
	err := s.tx(ctx, func(tx *sql.Tx) error {
		in, err := intentForUpdate(ctx, tx, s, intentID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
			return err
		}
		replaced, err = putObjectTx(ctx, tx, s, obj)
		return err
	})
	if err != nil {
		return nil, err
	}
	return replaced, nil
}

// Relocate points bucket/key at the copy intent covers, leaving everything a
// client can see about the object as it was. It only happens if the key still
// points at fromPath: when a client overwrote or deleted the object
// meanwhile, the new copy is queued for deletion and ErrChanged is returned.
// The old copy is deleted after keep, for readers already sent to it.
func (s *Store) Relocate(ctx context.Context, intentID, bucket, key, fromPath string, keep time.Duration) error {
	changed := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		in, err := intentForUpdate(ctx, tx, s, intentID)
		if err != nil {
			return err
		}
		cur, err := getForUpdate(ctx, tx, s, bucket, key)
		if err != nil {
			return err
		}
		if cur == nil || cur.Path != fromPath {
			// Commit the abandonment; the caller learns via ErrChanged.
			changed = true
			return abandonIntentTx(ctx, tx, s, in)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET backend = ?, path = ? WHERE bucket = ? AND object_key = ?`, in.Backend, in.Path, bucket, key); err != nil {
			return err
		}
		return enqueueDeleteIn(ctx, tx, s, cur.Backend, cur.Path, cur.Size, keep)
	})
	if err == nil && changed {
		return ErrChanged
	}
	return err
}

// putObjectTx makes obj the live row for its key, queueing the copy it
// replaces (if any) for deletion, and returns that replaced object.
func putObjectTx(ctx context.Context, tx *sql.Tx, s *Store, obj *Object) (*Object, error) {
	cur, err := getForUpdate(ctx, tx, s, obj.Bucket, obj.Key)
	if err != nil {
		return nil, err
	}
	meta := metaJSON(obj.Meta)
	if cur == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO objects (`+objectCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			obj.Bucket, obj.Key, obj.Backend, obj.Path, obj.Size, obj.ETag, obj.SHA256, obj.ContentType, meta, obj.CreatedAt, obj.UpdatedAt, obj.LastReadAt)
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET backend = ?, path = ?, size = ?, etag = ?, sha256 = ?, content_type = ?, meta = ?, created_at = ?, updated_at = ?, last_read_at = ? WHERE bucket = ? AND object_key = ?`,
		obj.Backend, obj.Path, obj.Size, obj.ETag, obj.SHA256, obj.ContentType, meta, obj.CreatedAt, obj.UpdatedAt, obj.LastReadAt, obj.Bucket, obj.Key); err != nil {
		return nil, err
	}
	if cur.Path == obj.Path {
		return nil, nil
	}
	return cur, enqueueDelete(ctx, tx, s, cur.Backend, cur.Path, cur.Size)
}

// Delete removes bucket/key and queues its bytes for deletion. It returns the
// removed object, or nil if there was none.
func (s *Store) Delete(ctx context.Context, bucket, key string) (*Object, error) {
	var removed *Object
	err := s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := getForUpdate(ctx, tx, s, bucket, key)
		if err != nil || cur == nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM objects WHERE bucket = ? AND object_key = ?`,
			`DELETE FROM object_heat WHERE bucket = ? AND object_key = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, bucket, key); err != nil {
				return err
			}
		}
		removed = cur
		return enqueueDelete(ctx, tx, s, cur.Backend, cur.Path, cur.Size)
	})
	return removed, err
}

// BackendObjects counts the live objects and bytes on each backend.
func (s *Store) BackendObjects(ctx context.Context) (map[string][2]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT backend, COUNT(*), COALESCE(SUM(size), 0) FROM objects GROUP BY backend`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]int64{}
	for rows.Next() {
		var b string
		var n, sz int64
		if err := rows.Scan(&b, &n, &sz); err != nil {
			return nil, err
		}
		out[b] = [2]int64{n, sz}
	}
	return out, rows.Err()
}
