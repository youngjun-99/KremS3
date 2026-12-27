// Package store is krems3's metadata database: where every object lives, the
// space reserved for uploads in flight, the job queue, and request usage.
// It runs on SQLite (the default) or MySQL 8.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"github.com/youngjun-99/krems3/internal/legacy"
)

type Dialect int

const (
	SQLite Dialect = iota
	MySQL
)

func (d Dialect) String() string {
	if d == MySQL {
		return "mysql"
	}
	return "sqlite"
}

var (
	ErrNotFound = errors.New("store: not found")
	ErrNoSpace  = errors.New("store: backend quota exhausted")
	ErrChanged  = errors.New("store: object changed since it was read")
)

type Store struct {
	db  *sql.DB
	d   Dialect
	Now func() time.Time
}

// Open connects to dsn and brings the schema up to date. An empty dsn means
// SQLite at ./krems3.db; "sqlite:<path>" picks another file; "mysql://..."
// takes a go-sql-driver DSN after the scheme.
func Open(ctx context.Context, dsn string) (*Store, error) {
	s := &Store{Now: time.Now}
	switch {
	case dsn == "" || strings.HasPrefix(dsn, "sqlite:"):
		path := strings.TrimPrefix(dsn, "sqlite:")
		if path == "" {
			path = legacy.File("krems3.db", "darak.db")
		}
		db, err := sql.Open("sqlite", "file:"+sqliteURIPath.Replace(path)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)")
		if err != nil {
			return nil, err
		}
		// One connection serialises every transaction, which is what the
		// quota check relies on; transactions never wait on backend I/O.
		db.SetMaxOpenConns(1)
		s.db, s.d = db, SQLite
	case strings.HasPrefix(dsn, "mysql://"):
		raw := strings.TrimPrefix(dsn, "mysql://")
		if !strings.Contains(raw, "charset=") {
			if strings.Contains(raw, "?") {
				raw += "&charset=utf8mb4"
			} else {
				raw += "?charset=utf8mb4"
			}
		}
		cfg, err := mysql.ParseDSN(raw)
		if err != nil {
			return nil, fmt.Errorf("store: mysql dsn: %w", err)
		}
		cfg.ParseTime = false
		conn, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, err
		}
		db := sql.OpenDB(conn)
		db.SetMaxOpenConns(16)
		db.SetConnMaxLifetime(5 * time.Minute)
		s.db, s.d = db, MySQL
	default:
		return nil, fmt.Errorf("store: unsupported dsn %q (want empty, sqlite:<path> or mysql://...)", dsn)
	}
	if err := s.db.PingContext(ctx); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error      { return s.db.Close() }
func (s *Store) Dialect() Dialect  { return s.d }
func (s *Store) nowMs() int64      { return s.Now().UnixMilli() }
func (s *Store) forUpdate() string { return map[Dialect]string{SQLite: "", MySQL: " FOR UPDATE"}[s.d] }

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER NOT NULL PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	var cur int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&cur); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	for i, m := range migrations {
		v := i + 1
		if v <= cur {
			continue
		}
		stmts := m.sqlite
		if s.d == MySQL {
			stmts = m.mysql
		}
		for _, q := range stmts {
			if m := addColumn.FindStringSubmatch(q); m != nil {
				has, err := s.hasColumn(ctx, m[1], m[2])
				if err != nil {
					return fmt.Errorf("store: migration %d: %w", v, err)
				}
				if has {
					continue
				}
			}
			if _, err := s.db.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("store: migration %d: %w", v, err)
			}
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, s.nowMs()); err != nil {
			return fmt.Errorf("store: migration %d: %w", v, err)
		}
	}
	return nil
}

// sqliteURIPath escapes what a file: URI would otherwise read as the start of
// its query (?) or fragment (#), and % itself, so the database opened is the
// file the path names: a path with "#" in it used to open the file named by
// the part before it.
var sqliteURIPath = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// addColumn matches the one statement with no IF NOT EXISTS form in SQLite
// or MySQL 8; migrate skips it when the column is already there.
var addColumn = regexp.MustCompile(`^ALTER TABLE (\w+) ADD COLUMN (\w+) `)

func (s *Store) hasColumn(ctx context.Context, table, column string) (bool, error) {
	q := `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`
	if s.d == MySQL {
		q = `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`
	}
	var n int
	err := s.db.QueryRowContext(ctx, q, table, column).Scan(&n)
	return n > 0, err
}

// Every statement is idempotent so a migration interrupted halfway (MySQL
// commits DDL implicitly) can simply run again.
var migrations = []struct{ sqlite, mysql []string }{
	{
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS objects (
				bucket TEXT NOT NULL,
				object_key TEXT NOT NULL,
				backend TEXT NOT NULL,
				path TEXT NOT NULL,
				size INTEGER NOT NULL,
				etag TEXT NOT NULL,
				sha256 TEXT NOT NULL,
				content_type TEXT NOT NULL,
				meta TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				last_read_at INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket, object_key)
			) WITHOUT ROWID`,
			`CREATE INDEX IF NOT EXISTS objects_backend ON objects (backend)`,
			`CREATE TABLE IF NOT EXISTS backend_state (
				name TEXT NOT NULL PRIMARY KEY,
				used_bytes INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE IF NOT EXISTS intents (
				id TEXT NOT NULL PRIMARY KEY,
				backend TEXT NOT NULL,
				path TEXT NOT NULL,
				bytes INTEGER NOT NULL,
				kind TEXT NOT NULL,
				created_at INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS intents_created ON intents (created_at)`,
			`CREATE TABLE IF NOT EXISTS jobs (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				kind TEXT NOT NULL,
				backend TEXT NOT NULL,
				path TEXT NOT NULL,
				bytes INTEGER NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				next_at INTEGER NOT NULL,
				last_error TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS jobs_next ON jobs (next_at)`,
			`CREATE TABLE IF NOT EXISTS jobs_dead (
				id INTEGER NOT NULL PRIMARY KEY,
				kind TEXT NOT NULL,
				backend TEXT NOT NULL,
				path TEXT NOT NULL,
				bytes INTEGER NOT NULL,
				attempts INTEGER NOT NULL,
				last_error TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				died_at INTEGER NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS usage_counters (
				backend TEXT NOT NULL,
				period TEXT NOT NULL,
				metric TEXT NOT NULL,
				amount INTEGER NOT NULL,
				PRIMARY KEY (backend, period, metric)
			) WITHOUT ROWID`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS objects (
				bucket VARCHAR(63) NOT NULL,
				object_key VARBINARY(1024) NOT NULL,
				backend VARCHAR(64) NOT NULL,
				path VARBINARY(1100) NOT NULL,
				size BIGINT NOT NULL,
				etag VARCHAR(80) NOT NULL,
				sha256 CHAR(64) NOT NULL,
				content_type VARCHAR(1024) NOT NULL,
				meta MEDIUMTEXT NOT NULL,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				last_read_at BIGINT NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket, object_key),
				INDEX objects_backend (backend)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS backend_state (
				name VARCHAR(64) NOT NULL PRIMARY KEY,
				used_bytes BIGINT NOT NULL DEFAULT 0
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS intents (
				id CHAR(36) NOT NULL PRIMARY KEY,
				backend VARCHAR(64) NOT NULL,
				path VARBINARY(1100) NOT NULL,
				bytes BIGINT NOT NULL,
				kind VARCHAR(16) NOT NULL,
				created_at BIGINT NOT NULL,
				INDEX intents_created (created_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS jobs (
				id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
				kind VARCHAR(16) NOT NULL,
				backend VARCHAR(64) NOT NULL,
				path VARBINARY(1100) NOT NULL,
				bytes BIGINT NOT NULL,
				attempts INT NOT NULL DEFAULT 0,
				next_at BIGINT NOT NULL,
				last_error TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				INDEX jobs_next (next_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS jobs_dead (
				id BIGINT NOT NULL PRIMARY KEY,
				kind VARCHAR(16) NOT NULL,
				backend VARCHAR(64) NOT NULL,
				path VARBINARY(1100) NOT NULL,
				bytes BIGINT NOT NULL,
				attempts INT NOT NULL,
				last_error TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				died_at BIGINT NOT NULL
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS usage_counters (
				backend VARCHAR(64) NOT NULL,
				period CHAR(7) NOT NULL,
				metric VARCHAR(32) NOT NULL,
				amount BIGINT NOT NULL,
				PRIMARY KEY (backend, period, metric)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 2: multipart uploads
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS multipart_uploads (
				upload_id TEXT NOT NULL PRIMARY KEY,
				bucket TEXT NOT NULL,
				object_key TEXT NOT NULL,
				backend TEXT NOT NULL,
				path TEXT NOT NULL,
				backend_upload_id TEXT NOT NULL,
				content_type TEXT NOT NULL,
				meta TEXT NOT NULL,
				state TEXT NOT NULL,
				created_at INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS mpu_key ON multipart_uploads (bucket, object_key, upload_id)`,
			`CREATE INDEX IF NOT EXISTS mpu_created ON multipart_uploads (created_at)`,
			`CREATE TABLE IF NOT EXISTS multipart_parts (
				upload_id TEXT NOT NULL,
				part_number INTEGER NOT NULL,
				size INTEGER NOT NULL,
				etag TEXT NOT NULL,
				backend_etag TEXT NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (upload_id, part_number)
			) WITHOUT ROWID`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS multipart_uploads (
				upload_id CHAR(36) NOT NULL PRIMARY KEY,
				bucket VARCHAR(63) NOT NULL,
				object_key VARBINARY(1024) NOT NULL,
				backend VARCHAR(64) NOT NULL,
				path VARBINARY(1100) NOT NULL,
				backend_upload_id VARCHAR(1024) NOT NULL,
				content_type VARCHAR(1024) NOT NULL,
				meta MEDIUMTEXT NOT NULL,
				state VARCHAR(16) NOT NULL,
				created_at BIGINT NOT NULL,
				INDEX mpu_key (bucket, object_key, upload_id),
				INDEX mpu_created (created_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS multipart_parts (
				upload_id CHAR(36) NOT NULL,
				part_number INT NOT NULL,
				size BIGINT NOT NULL,
				etag VARCHAR(80) NOT NULL,
				backend_etag VARCHAR(256) NOT NULL,
				updated_at BIGINT NOT NULL,
				PRIMARY KEY (upload_id, part_number)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 3: multipart size hints (an upload's own reservation, and the part intents drawing on it)
		sqlite: []string{
			`ALTER TABLE multipart_uploads ADD COLUMN hint_bytes INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE multipart_uploads ADD COLUMN reserved_bytes INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE intents ADD COLUMN upload_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE intents ADD COLUMN upload_bytes INTEGER NOT NULL DEFAULT 0`,
		},
		mysql: []string{
			`ALTER TABLE multipart_uploads ADD COLUMN hint_bytes BIGINT NOT NULL DEFAULT 0`,
			`ALTER TABLE multipart_uploads ADD COLUMN reserved_bytes BIGINT NOT NULL DEFAULT 0`,
			`ALTER TABLE intents ADD COLUMN upload_id VARCHAR(36) NOT NULL DEFAULT ''`,
			`ALTER TABLE intents ADD COLUMN upload_bytes BIGINT NOT NULL DEFAULT 0`,
		},
	},
	{ // 4: admin console accounts and their sessions
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS console_users (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				username TEXT NOT NULL UNIQUE,
				display_name TEXT NOT NULL,
				role TEXT NOT NULL,
				password_hash TEXT NOT NULL,
				must_change_password INTEGER NOT NULL DEFAULT 0,
				created_at INTEGER NOT NULL,
				last_login_at INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE IF NOT EXISTS console_sessions (
				id TEXT NOT NULL PRIMARY KEY,
				user_id INTEGER NOT NULL,
				created_at INTEGER NOT NULL,
				last_seen_at INTEGER NOT NULL,
				user_agent TEXT NOT NULL,
				ip TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS console_sessions_user ON console_sessions (user_id)`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS console_users (
				id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
				username VARCHAR(64) NOT NULL,
				display_name VARCHAR(256) NOT NULL,
				role VARCHAR(16) NOT NULL,
				password_hash VARCHAR(255) NOT NULL,
				must_change_password TINYINT NOT NULL DEFAULT 0,
				created_at BIGINT NOT NULL,
				last_login_at BIGINT NOT NULL DEFAULT 0,
				UNIQUE INDEX console_users_username (username)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS console_sessions (
				id CHAR(64) NOT NULL PRIMARY KEY,
				user_id BIGINT NOT NULL,
				created_at BIGINT NOT NULL,
				last_seen_at BIGINT NOT NULL,
				user_agent VARCHAR(512) NOT NULL,
				ip VARCHAR(64) NOT NULL,
				INDEX console_sessions_user (user_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 5: backends managed in the console (settings as JSON, the secret sealed)
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS backends (
				name TEXT NOT NULL PRIMARY KEY,
				position INTEGER NOT NULL,
				settings TEXT NOT NULL,
				secret TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS backends (
				name VARCHAR(64) NOT NULL PRIMARY KEY,
				position INT NOT NULL,
				settings MEDIUMTEXT NOT NULL,
				secret TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 6: single sign-on identities linked to console accounts
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS console_identities (
				issuer TEXT NOT NULL,
				subject TEXT NOT NULL,
				user_id INTEGER NOT NULL UNIQUE,
				created_at INTEGER NOT NULL,
				PRIMARY KEY (issuer, subject)
			)`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS console_identities (
				issuer VARCHAR(255) NOT NULL,
				subject VARCHAR(255) NOT NULL,
				user_id BIGINT NOT NULL,
				created_at BIGINT NOT NULL,
				PRIMARY KEY (issuer, subject),
				UNIQUE INDEX console_identities_user (user_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 7: reads per object and day (what tiering decides on), and backends being emptied
		sqlite: []string{
			`CREATE TABLE IF NOT EXISTS object_heat (
				bucket TEXT NOT NULL,
				object_key TEXT NOT NULL,
				day INTEGER NOT NULL,
				read_count INTEGER NOT NULL,
				PRIMARY KEY (bucket, object_key, day)
			) WITHOUT ROWID`,
			`CREATE INDEX IF NOT EXISTS object_heat_day ON object_heat (day)`,
			`CREATE TABLE IF NOT EXISTS drains (
				backend TEXT NOT NULL PRIMARY KEY,
				state TEXT NOT NULL,
				moved_objects INTEGER NOT NULL DEFAULT 0,
				moved_bytes INTEGER NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL,
				started_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
		},
		mysql: []string{
			`CREATE TABLE IF NOT EXISTS object_heat (
				bucket VARCHAR(63) NOT NULL,
				object_key VARBINARY(1024) NOT NULL,
				day INT NOT NULL,
				read_count BIGINT NOT NULL,
				PRIMARY KEY (bucket, object_key, day),
				INDEX object_heat_day (day)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
			`CREATE TABLE IF NOT EXISTS drains (
				backend VARCHAR(64) NOT NULL PRIMARY KEY,
				state VARCHAR(16) NOT NULL,
				moved_objects BIGINT NOT NULL DEFAULT 0,
				moved_bytes BIGINT NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL,
				started_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
	},
	{ // 8: which sessions single sign-on opened. Older ones do not say, so accounts with an identity sign in again
		sqlite: []string{
			`ALTER TABLE console_sessions ADD COLUMN sso TEXT NOT NULL DEFAULT ''`,
			`DELETE FROM console_sessions WHERE user_id IN (SELECT user_id FROM console_identities)`,
		},
		mysql: []string{
			`ALTER TABLE console_sessions ADD COLUMN sso VARCHAR(64) NOT NULL DEFAULT ''`,
			`DELETE FROM console_sessions WHERE user_id IN (SELECT user_id FROM console_identities)`,
		},
	},
}
