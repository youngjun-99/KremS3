package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

// Admin console accounts and login sessions. A session row is keyed by the
// SHA-256 of the token in the browser's cookie, so the database never holds
// a usable token.

const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

var (
	ErrConflict  = errors.New("store: already exists")
	ErrLastAdmin = errors.New("store: the last admin cannot be removed or demoted")
	// ErrStalePassword means the password changed after the caller checked it.
	ErrStalePassword = errors.New("store: the password has changed in the meantime")
)

// ConsoleUser is a console login account.
type ConsoleUser struct {
	ID                 int64
	Username           string
	DisplayName        string
	Role               string
	PasswordHash       string // bcrypt; empty for an account only single sign-on can open
	MustChangePassword bool
	CreatedAt          int64 // unix ms
	LastLoginAt        int64 // unix ms; 0 = never
	SSO                bool  // a single sign-on identity is linked
}

const consoleUserCols = `id, username, display_name, role, password_hash, must_change_password, created_at, last_login_at,
	EXISTS (SELECT 1 FROM console_identities WHERE console_identities.user_id = console_users.id)`

func scanConsoleUser(r scanner) (*ConsoleUser, error) {
	var u ConsoleUser
	var must, sso int
	if err := r.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &u.PasswordHash, &must, &u.CreatedAt, &u.LastLoginAt, &sso); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.MustChangePassword, u.SSO = must != 0, sso != 0
	return &u, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1062
	}
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// CountConsoleUsers returns how many console accounts exist.
func (s *Store) CountConsoleUsers(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM console_users`).Scan(&n)
	return n, err
}

// CreateConsoleUser inserts u, filling in its ID and CreatedAt. A taken
// username fails with ErrConflict.
func (s *Store) CreateConsoleUser(ctx context.Context, u *ConsoleUser) error {
	return s.insertConsoleUser(ctx, s.db, u)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) insertConsoleUser(ctx context.Context, db execer, u *ConsoleUser) error {
	u.CreatedAt = s.nowMs()
	res, err := db.ExecContext(ctx, `INSERT INTO console_users (username, display_name, role, password_hash, must_change_password, created_at, last_login_at) VALUES (?, ?, ?, ?, ?, ?, 0)`,
		u.Username, u.DisplayName, u.Role, u.PasswordHash, boolInt(u.MustChangePassword), u.CreatedAt)
	if isDuplicate(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	u.ID, err = res.LastInsertId()
	return err
}

// GetConsoleUser returns the account with id.
func (s *Store) GetConsoleUser(ctx context.Context, id int64) (*ConsoleUser, error) {
	return scanConsoleUser(s.db.QueryRowContext(ctx, `SELECT `+consoleUserCols+` FROM console_users WHERE id = ?`, id))
}

// GetConsoleUserByName returns the account called username.
func (s *Store) GetConsoleUserByName(ctx context.Context, username string) (*ConsoleUser, error) {
	return scanConsoleUser(s.db.QueryRowContext(ctx, `SELECT `+consoleUserCols+` FROM console_users WHERE username = ?`, username))
}

// ListConsoleUsers returns every account, ordered by username.
func (s *Store) ListConsoleUsers(ctx context.Context) ([]*ConsoleUser, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+consoleUserCols+` FROM console_users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ConsoleUser
	for rows.Next() {
		u, err := scanConsoleUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ConsoleUserChange lists the fields UpdateConsoleUser sets; nil leaves a
// field alone.
type ConsoleUserChange struct {
	Username           *string // taken by another account: ErrConflict
	DisplayName        *string
	Role               *string
	PasswordHash       *string
	MustChangePassword *bool

	IfPasswordHash *string // anything else stored by now: ErrStalePassword
	// ResetIdentity unlinks single sign-on from an account that already had
	// a password: whoever knew the old one may have linked their own.
	ResetIdentity bool
}

// lockAdmins locks every admin row (and, on MySQL, whatever else the scan
// touches) so concurrent demotions and deletions see a stable count. Admins
// are always locked before the target row, so two of them never deadlock.
func lockAdmins(ctx context.Context, tx *sql.Tx, s *Store) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM console_users WHERE role = ?`+s.forUpdate(), RoleAdmin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	admins := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		admins[id] = true
	}
	return admins, rows.Err()
}

// UpdateConsoleUser applies c to account id and returns the result. Demoting
// the only admin fails with ErrLastAdmin.
func (s *Store) UpdateConsoleUser(ctx context.Context, id int64, c ConsoleUserChange) (*ConsoleUser, error) {
	var out *ConsoleUser
	err := s.tx(ctx, func(tx *sql.Tx) error {
		admins, err := lockAdmins(ctx, tx, s)
		if err != nil {
			return err
		}
		u, err := scanConsoleUser(tx.QueryRowContext(ctx, `SELECT `+consoleUserCols+` FROM console_users WHERE id = ?`+s.forUpdate(), id))
		if err != nil {
			return err
		}
		if c.Role != nil && *c.Role != RoleAdmin && admins[id] && len(admins) == 1 {
			return ErrLastAdmin
		}
		if c.IfPasswordHash != nil && u.PasswordHash != *c.IfPasswordHash {
			return ErrStalePassword
		}
		if c.ResetIdentity && u.PasswordHash != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM console_identities WHERE user_id = ?`, id); err != nil {
				return err
			}
			u.SSO = false
		}
		if c.Username != nil {
			u.Username = *c.Username
		}
		if c.DisplayName != nil {
			u.DisplayName = *c.DisplayName
		}
		if c.Role != nil {
			u.Role = *c.Role
		}
		if c.PasswordHash != nil {
			u.PasswordHash = *c.PasswordHash
		}
		if c.MustChangePassword != nil {
			u.MustChangePassword = *c.MustChangePassword
		}
		_, err = tx.ExecContext(ctx, `UPDATE console_users SET username = ?, display_name = ?, role = ?, password_hash = ?, must_change_password = ? WHERE id = ?`,
			u.Username, u.DisplayName, u.Role, u.PasswordHash, boolInt(u.MustChangePassword), id)
		if isDuplicate(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		out = u
		return nil
	})
	return out, err
}

// DeleteConsoleUser removes account id, its sessions and its identity. Removing the only
// admin fails with ErrLastAdmin.
func (s *Store) DeleteConsoleUser(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		admins, err := lockAdmins(ctx, tx, s)
		if err != nil {
			return err
		}
		if admins[id] && len(admins) == 1 {
			return ErrLastAdmin
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM console_users WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM console_identities WHERE user_id = ?`, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM console_sessions WHERE user_id = ?`, id)
		return err
	})
}

// RecordConsoleLogin sets an account's last_login_at.
func (s *Store) RecordConsoleLogin(ctx context.Context, id, at int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE console_users SET last_login_at = ? WHERE id = ?`, at, id)
	return err
}

// ConsoleSession is one logged-in browser. ID is the hex SHA-256 of the
// token the browser holds.
type ConsoleSession struct {
	ID         string
	UserID     int64
	CreatedAt  int64 // unix ms
	LastSeenAt int64 // unix ms
	UserAgent  string
	IP         string
	SSO        string // the single sign-on policy that let it in; "" for a password
}

const consoleSessionCols = `id, user_id, created_at, last_seen_at, user_agent, ip, sso`

func scanConsoleSession(r scanner) (*ConsoleSession, error) {
	var cs ConsoleSession
	if err := r.Scan(&cs.ID, &cs.UserID, &cs.CreatedAt, &cs.LastSeenAt, &cs.UserAgent, &cs.IP, &cs.SSO); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &cs, nil
}

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// CreateConsoleSession records a new session.
func (s *Store) CreateConsoleSession(ctx context.Context, cs *ConsoleSession) error {
	cs.UserAgent, cs.IP = truncate(cs.UserAgent, 512), truncate(cs.IP, 64)
	_, err := s.db.ExecContext(ctx, `INSERT INTO console_sessions (`+consoleSessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		cs.ID, cs.UserID, cs.CreatedAt, cs.LastSeenAt, cs.UserAgent, cs.IP, cs.SSO)
	return err
}

// GetConsoleSession returns the session with id.
func (s *Store) GetConsoleSession(ctx context.Context, id string) (*ConsoleSession, error) {
	return scanConsoleSession(s.db.QueryRowContext(ctx, `SELECT `+consoleSessionCols+` FROM console_sessions WHERE id = ?`, id))
}

// ListConsoleSessions returns userID's sessions, most recently used first.
func (s *Store) ListConsoleSessions(ctx context.Context, userID int64) ([]*ConsoleSession, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+consoleSessionCols+` FROM console_sessions WHERE user_id = ? ORDER BY last_seen_at DESC, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ConsoleSession
	for rows.Next() {
		cs, err := scanConsoleSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cs)
	}
	return out, rows.Err()
}

// TouchConsoleSession moves a session's last_seen_at forward.
func (s *Store) TouchConsoleSession(ctx context.Context, id string, at int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE console_sessions SET last_seen_at = ? WHERE id = ? AND last_seen_at < ?`, at, id, at)
	return err
}

// DeleteConsoleSession ends one session; ErrNotFound if it was not there.
func (s *Store) DeleteConsoleSession(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM console_sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteConsoleSessions ends every session of userID except keep ("" for
// none).
func (s *Store) DeleteConsoleSessions(ctx context.Context, userID int64, keep string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM console_sessions WHERE user_id = ? AND id <> ?`, userID, keep)
	return err
}

// DeleteExpiredConsoleSessions removes sessions last used before idleBefore
// or created before createdBefore (both unix ms).
func (s *Store) DeleteExpiredConsoleSessions(ctx context.Context, idleBefore, createdBefore int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM console_sessions WHERE last_seen_at < ? OR created_at < ?`, idleBefore, createdBefore)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// BucketObjects counts the live objects and bytes in each bucket.
func (s *Store) BucketObjects(ctx context.Context) (map[string][2]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT bucket, COUNT(*), COALESCE(SUM(size), 0) FROM objects GROUP BY bucket`)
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
