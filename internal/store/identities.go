package store

import (
	"context"
	"database/sql"
	"errors"
)

// ErrIdentityTaken means a single sign-on identity already belongs to
// another console account.
var ErrIdentityTaken = errors.New("store: the identity is linked to another account")

// GetConsoleUserByIdentity returns the account linked to an OpenID Connect
// identity.
func (s *Store) GetConsoleUserByIdentity(ctx context.Context, issuer, subject string) (*ConsoleUser, error) {
	return scanConsoleUser(s.db.QueryRowContext(ctx, `SELECT `+consoleUserCols+` FROM console_users
		WHERE id = (SELECT user_id FROM console_identities WHERE issuer = ? AND subject = ?)`, issuer, subject))
}

// LinkConsoleIdentity ties an identity to account id, replacing the one the
// account had.
func (s *Store) LinkConsoleIdentity(ctx context.Context, id int64, issuer, subject string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM console_identities WHERE user_id = ?`, id); err != nil {
			return err
		}
		return s.insertIdentity(ctx, tx, id, issuer, subject)
	})
}

// CreateConsoleUserWithIdentity inserts an account and its identity together,
// so a failed first sign-in never leaves an account nobody can open.
func (s *Store) CreateConsoleUserWithIdentity(ctx context.Context, u *ConsoleUser, issuer, subject string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := s.insertConsoleUser(ctx, tx, u); err != nil {
			return err
		}
		return s.insertIdentity(ctx, tx, u.ID, issuer, subject)
	})
	u.SSO = err == nil
	return err
}

func (s *Store) insertIdentity(ctx context.Context, tx *sql.Tx, id int64, issuer, subject string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO console_identities (issuer, subject, user_id, created_at) VALUES (?, ?, ?, ?)`,
		issuer, subject, id, s.nowMs())
	if isDuplicate(err) {
		return ErrIdentityTaken
	}
	return err
}

// UnlinkConsoleIdentity removes the identity of account id, if it has one.
func (s *Store) UnlinkConsoleIdentity(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM console_identities WHERE user_id = ?`, id)
	return err
}
