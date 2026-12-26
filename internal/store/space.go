package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Space accounting. backend_state.used_bytes is every byte krems3 may have put
// on a backend: live objects, uploads in flight (intents and multipart
// uploads' own reservations) and copies queued for deletion. It goes up when
// an intent reserves space and down only when a delete job finishes or an
// intent is cancelled before anything was sent (what is left of a multipart
// upload's own reservation counts as such), so the quota check never lets
// krems3 overfill a backend.

// Intent is space reserved for one upload in flight.
type Intent struct {
	ID        string
	Backend   string
	Path      string
	Bytes     int64
	Kind      string
	CreatedAt int64
	// A part of a multipart upload with a size hint: UploadBytes of Bytes
	// were taken from that upload's reservation rather than the backend's
	// free space, and go back to it if the part is cancelled.
	UploadID    string
	UploadBytes int64
}

// Intent kinds that never leave bytes worth deleting at their path when
// abandoned, so reclaiming them simply releases the space.
const (
	IntentPart   = "part"   // one part of a multipart upload (the path is the upload's)
	IntentUpload = "upload" // a multipart upload's announced size, until CreateUpload takes it over
)

const intentCols = `id, backend, path, bytes, kind, created_at, upload_id, upload_bytes`

func scanIntent(r scanner) (*Intent, error) {
	var in Intent
	err := r.Scan(&in.ID, &in.Backend, &in.Path, &in.Bytes, &in.Kind, &in.CreatedAt, &in.UploadID, &in.UploadBytes)
	return &in, err
}

// EnsureBackends creates the accounting rows for the configured backends.
func (s *Store) EnsureBackends(ctx context.Context, names []string) error {
	ins := `INSERT OR IGNORE INTO backend_state (name, used_bytes) VALUES (?, 0)`
	if s.d == MySQL {
		ins = `INSERT IGNORE INTO backend_state (name, used_bytes) VALUES (?, 0)`
	}
	for _, n := range names {
		if _, err := s.db.ExecContext(ctx, ins, n); err != nil {
			return err
		}
	}
	return nil
}

// Reserve claims bytes on backend for an upload to path, failing with
// ErrNoSpace if that would take the backend past quota.
func (s *Store) Reserve(ctx context.Context, id, backend string, quota, bytes int64, path, kind string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := claimTx(ctx, tx, s, backend, quota, bytes); err != nil {
			return err
		}
		return insertIntent(ctx, tx, s, &Intent{ID: id, Backend: backend, Path: path, Bytes: bytes, Kind: kind})
	})
}

// claimTx adds bytes to backend's used_bytes unless that would pass quota.
func claimTx(ctx context.Context, tx *sql.Tx, s *Store, backend string, quota, bytes int64) error {
	var used int64
	err := tx.QueryRowContext(ctx, `SELECT used_bytes FROM backend_state WHERE name = ?`+s.forUpdate(), backend).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: unknown backend %q", backend)
	}
	if err != nil {
		return err
	}
	if used+bytes > quota {
		return ErrNoSpace
	}
	_, err = tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes + ? WHERE name = ?`, bytes, backend)
	return err
}

func insertIntent(ctx context.Context, tx *sql.Tx, s *Store, in *Intent) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO intents (`+intentCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.Backend, in.Path, in.Bytes, in.Kind, s.nowMs(), in.UploadID, in.UploadBytes)
	return err
}

func intentForUpdate(ctx context.Context, tx *sql.Tx, s *Store, id string) (*Intent, error) {
	in, err := scanIntent(tx.QueryRowContext(ctx, `SELECT `+intentCols+` FROM intents WHERE id = ?`+s.forUpdate(), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return in, err
}

// CancelIntent releases a reservation for an upload that never sent a byte.
// What a part took from its upload's reservation goes back there while the
// upload is active.
func (s *Store) CancelIntent(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		in, err := intentForUpdate(ctx, tx, s, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, id); err != nil {
			return err
		}
		var back int64
		if in.UploadBytes > 0 {
			u, err := uploadForUpdate(ctx, tx, s, in.UploadID)
			if err != nil && !errors.Is(err, ErrNoSuchUpload) {
				return err
			}
			if back, err = refundTx(ctx, tx, u, in.UploadBytes); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes - ? WHERE name = ?`, in.Bytes-back, in.Backend)
		return err
	})
}

// AbandonIntent gives up on an upload that may have left bytes behind: the
// path is queued for deletion and the space stays reserved until that runs.
func (s *Store) AbandonIntent(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		in, err := intentForUpdate(ctx, tx, s, id)
		if err != nil {
			return err
		}
		return abandonIntentTx(ctx, tx, s, in)
	})
}

func abandonIntentTx(ctx context.Context, tx *sql.Tx, s *Store, in *Intent) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM intents WHERE id = ?`, in.ID); err != nil {
		return err
	}
	return enqueueDelete(ctx, tx, s, in.Backend, in.Path, in.Bytes)
}

// StaleIntents lists intents created before cutoff (unix ms). A multipart
// upload's own reservation is not an intent once the upload is recorded, so
// it is never listed here.
func (s *Store) StaleIntents(ctx context.Context, cutoff int64, limit int) ([]Intent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+intentCols+` FROM intents WHERE created_at < ? ORDER BY created_at LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Intent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *in)
	}
	return out, rows.Err()
}

// UsedBytes returns used_bytes for every backend.
func (s *Store) UsedBytes(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, used_bytes FROM backend_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var n string
		var b int64
		if err := rows.Scan(&n, &b); err != nil {
			return nil, err
		}
		out[n] = b
	}
	return out, rows.Err()
}

// EnqueueOrphan queues a copy nothing accounts for (one sync found, or one a
// completion left behind) for deletion, counting its bytes until then.
func (s *Store) EnqueueOrphan(ctx context.Context, backend, path string, bytes int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE backend_state SET used_bytes = used_bytes + ? WHERE name = ?`, bytes, backend); err != nil {
			return err
		}
		return enqueueDelete(ctx, tx, s, backend, path, bytes)
	})
}
