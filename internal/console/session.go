package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/youngjun-99/krems3/internal/store"
)

// Sessions: the browser holds a random token, the database holds its
// SHA-256 (console_sessions.id), so a database dump grants no access. A
// session ends after idle without use or max after login, whichever comes
// first. krems3 runs as one process, so a small in-memory cache in front of
// the table is authoritative for everything this process revokes.

const (
	// sessionCacheTTL bounds how long a cached session may hide a change
	// made to the database by something other than this process.
	sessionCacheTTL = 30 * time.Second
	// touchEvery limits how often last_seen_at is written back.
	touchEvery = time.Minute
	// ssoSessionMax ends a session single sign-on opened, even one in use.
	// The console only hears about a removed account or group when someone
	// signs in, so this is how long a removal can take to reach it.
	ssoSessionMax = 8 * time.Hour
)

// principal is the logged-in user behind a request.
type principal struct {
	user    store.ConsoleUser
	session store.ConsoleSession
}

type cachedSession struct {
	p       principal
	fetched time.Time
}

type sessions struct {
	st        *store.Store
	idle, max time.Duration
	now       func() time.Time
	log       *slog.Logger
	ssoPolicy string // sessions opened under another policy are over; "" when single sign-on is off

	mu    sync.Mutex
	cache map[string]*cachedSession // session id -> entry
	gen   uint64                    // bumped by every eviction
}

func newSessions(st *store.Store, idle, max time.Duration, now func() time.Time, log *slog.Logger) *sessions {
	return &sessions{st: st, idle: idle, max: max, now: now, log: log, cache: map[string]*cachedSession{}}
}

func tokenID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (m *sessions) live(cs *store.ConsoleSession, now time.Time) bool {
	limit := m.max
	if cs.SSO != "" {
		if cs.SSO != m.ssoPolicy {
			return false
		}
		limit = min(limit, ssoSessionMax)
	}
	return now.Sub(time.UnixMilli(cs.LastSeenAt)) < m.idle && now.Sub(time.UnixMilli(cs.CreatedAt)) < limit
}

// create opens a session for u, as it was when it proved who it is, and
// returns the token for its cookie. sso is the policy that let u in, "" for a
// password.
func (m *sessions) create(ctx context.Context, u *store.ConsoleUser, sso, userAgent, ip string) (string, principal, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", principal{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(b[:])
	now := m.now().UnixMilli()
	cs := &store.ConsoleSession{ID: tokenID(token), UserID: u.ID, CreatedAt: now, LastSeenAt: now, UserAgent: userAgent, IP: ip, SSO: sso}
	if err := m.st.CreateConsoleSession(ctx, cs); err != nil {
		return "", principal{}, err
	}
	// A password change ends the sessions there are. If one came between the
	// check and this session, it has missed it.
	if cur, err := m.st.GetConsoleUser(ctx, u.ID); err != nil || cur.PasswordHash != u.PasswordHash {
		_ = m.st.DeleteConsoleSession(ctx, cs.ID)
		if err == nil || errors.Is(err, store.ErrNotFound) {
			err = errUnauthorized
		}
		return "", principal{}, err
	}
	return token, principal{user: *u, session: *cs}, nil
}

// verify returns the principal for a cookie token, or errUnauthorized.
func (m *sessions) verify(ctx context.Context, token string) (principal, error) {
	id := tokenID(token)
	now := m.now()

	m.mu.Lock()
	e := m.cache[id]
	if e != nil && now.Sub(e.fetched) > sessionCacheTTL {
		delete(m.cache, id)
		e = nil
	}
	gen := m.gen
	m.mu.Unlock()

	if e == nil {
		cs, err := m.st.GetConsoleSession(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return principal{}, errUnauthorized
		}
		if err != nil {
			return principal{}, err
		}
		u, err := m.st.GetConsoleUser(ctx, cs.UserID)
		if errors.Is(err, store.ErrNotFound) {
			return principal{}, errUnauthorized
		}
		if err != nil {
			return principal{}, err
		}
		e = &cachedSession{p: principal{user: *u, session: *cs}, fetched: now}
		m.mu.Lock()
		if m.gen == gen { // nothing was revoked while we read
			m.cache[id] = e
		}
		m.mu.Unlock()
	}

	m.mu.Lock()
	p := e.p
	if !m.live(&p.session, now) {
		delete(m.cache, id)
		m.gen++
		m.mu.Unlock()
		if err := m.st.DeleteConsoleSession(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			m.log.Warn("console: removing an expired session", "err", err)
		}
		return principal{}, errUnauthorized
	}
	touch := now.Sub(time.UnixMilli(p.session.LastSeenAt)) >= touchEvery
	if touch {
		p.session.LastSeenAt = now.UnixMilli()
		e.p.session.LastSeenAt = p.session.LastSeenAt
	}
	m.mu.Unlock()
	if touch {
		if err := m.st.TouchConsoleSession(ctx, id, p.session.LastSeenAt); err != nil {
			m.log.Warn("console: recording session use", "err", err)
		}
	}
	return p, nil
}

func (m *sessions) evict(match func(id string, p *principal) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.cache {
		if match(id, &e.p) {
			delete(m.cache, id)
		}
	}
	m.gen++
}

// revoke ends one session.
func (m *sessions) revoke(ctx context.Context, id string) error {
	m.evict(func(k string, _ *principal) bool { return k == id })
	return m.st.DeleteConsoleSession(ctx, id)
}

// revokeUser ends every session of userID except keep ("" for none).
func (m *sessions) revokeUser(ctx context.Context, userID int64, keep string) error {
	m.evict(func(k string, p *principal) bool { return p.user.ID == userID && k != keep })
	return m.st.DeleteConsoleSessions(ctx, userID, keep)
}

// forgetUser drops cached copies of userID's account after it changed, so
// the next request sees the new role or password state.
func (m *sessions) forgetUser(userID int64) {
	m.evict(func(_ string, p *principal) bool { return p.user.ID == userID })
}

// gc removes sessions that have expired.
func (m *sessions) gc(ctx context.Context) {
	now := m.now()
	if _, err := m.st.DeleteExpiredConsoleSessions(ctx, now.Add(-m.idle).UnixMilli(), now.Add(-m.max).UnixMilli()); err != nil {
		m.log.Warn("console: removing expired sessions", "err", err)
	}
}
