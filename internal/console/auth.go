package console

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/youngjun-99/krems3/internal/store"
)

type userView struct {
	ID                 int64  `json:"id"`
	Username           string `json:"username"`
	DisplayName        string `json:"display_name"`
	Role               string `json:"role"`
	MustChangePassword bool   `json:"must_change_password"`
	CreatedAt          int64  `json:"created_at"`
	LastLoginAt        int64  `json:"last_login_at"`
	SSO                bool   `json:"sso"`
	HasPassword        bool   `json:"has_password"`
}

func toUserView(u *store.ConsoleUser) userView {
	return userView{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role,
		MustChangePassword: u.MustChangePassword, CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt,
		SSO: u.SSO, HasPassword: u.PasswordHash != ""}
}

var usernameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._@-]{0,63}$`)

const usernameRule = "username must be 1-64 lowercase letters, digits or . _ @ -, starting with a letter or digit"

func normalizeUsername(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
func usernameOK(s string) bool          { return usernameRe.MatchString(s) }

func checkPassword(pw string) error {
	if len(pw) < minPasswordLen {
		return invalid("the password must be at least 8 characters")
	}
	if len(pw) > maxPasswordLen {
		return invalid("the password must be at most 72 bytes")
	}
	return nil
}

func (c *Console) hash(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), c.cost)
	return string(h), err
}

func (c *Console) throttled(username string) error {
	if wait, blocked := c.throttle.blocked(username); blocked {
		e := errorf(http.StatusTooManyRequests, "slow_down", "too many wrong passwords; try again later")
		e.retryAfter = wait
		return e
	}
	return nil
}

func (c *Console) login(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	username := normalizeUsername(req.Username)
	if err := c.throttled(username); err != nil {
		return err
	}
	bad := errorf(http.StatusUnauthorized, "unauthorized", "wrong username or password")
	u, err := c.st.GetConsoleUserByName(r.Context(), username)
	if errors.Is(err, store.ErrNotFound) {
		c.dummyOnce.Do(func() { c.dummyHash, _ = bcrypt.GenerateFromPassword([]byte("krems3-dummy-password"), c.cost) })
		bcrypt.CompareHashAndPassword(c.dummyHash, []byte(req.Password))
		c.throttle.fail(username)
		return bad
	}
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.Password)) != nil {
		c.throttle.fail(username)
		c.log.Warn("console: failed login", "username", username, "ip", clientIP(r))
		return bad
	}
	c.throttle.reset(username)
	if err := c.openSession(w, r, u, ""); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toUserView(u))
	return nil
}

// openSession signs u in to this browser. sso is the single sign-on policy
// that let u in, "" for a password.
func (c *Console) openSession(w http.ResponseWriter, r *http.Request, u *store.ConsoleUser, sso string) error {
	c.sessions.gc(r.Context())
	token, _, err := c.sessions.create(r.Context(), u, sso, r.UserAgent(), clientIP(r))
	if err != nil {
		return err
	}
	u.LastLoginAt = c.now().UnixMilli()
	if err := c.st.RecordConsoleLogin(r.Context(), u.ID, u.LastLoginAt); err != nil {
		return err
	}
	c.sessions.forgetUser(u.ID) // cached copies carry the old last_login_at
	c.setSessionCookie(w, r, token)
	return nil
}

func (c *Console) logout(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := c.sessions.revoke(r.Context(), p.session.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (c *Console) me(w http.ResponseWriter, r *http.Request, p *principal) error {
	writeJSON(w, http.StatusOK, toUserView(&p.user))
	return nil
}

// confirmPassword checks the password of the signed-in account again, before
// something a borrowed session must not be able to do.
func (c *Console) confirmPassword(r *http.Request, p *principal, password string) (*store.ConsoleUser, error) {
	if err := c.throttled(p.user.Username); err != nil {
		return nil, err
	}
	u, err := c.st.GetConsoleUser(r.Context(), p.user.ID)
	if err != nil {
		return nil, err
	}
	if u.PasswordHash == "" {
		return nil, conflict("this account signs in through single sign-on and has no password")
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		c.throttle.fail(p.user.Username)
		return nil, invalid("the current password is wrong")
	}
	return u, nil
}

func (c *Console) changePassword(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	u, err := c.confirmPassword(r, p, req.Current)
	if err != nil {
		return err
	}
	if err := checkPassword(req.New); err != nil {
		return err
	}
	hash, err := c.hash(req.New)
	if err != nil {
		return err
	}
	no := false
	_, err = c.st.UpdateConsoleUser(r.Context(), u.ID, store.ConsoleUserChange{PasswordHash: &hash, MustChangePassword: &no,
		IfPasswordHash: &u.PasswordHash})
	if errors.Is(err, store.ErrStalePassword) {
		return conflict("the password was changed somewhere else at the same time; sign in again")
	}
	if err != nil {
		return err
	}
	// Whoever else knew the old password is logged out; this browser stays.
	if err := c.sessions.revokeUser(r.Context(), u.ID, p.session.ID); err != nil {
		return err
	}
	c.sessions.forgetUser(u.ID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type sessionView struct {
	ID         string `json:"id"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	UserAgent  string `json:"user_agent"`
	IP         string `json:"ip"`
	Current    bool   `json:"current"`
}

func (c *Console) listSessions(w http.ResponseWriter, r *http.Request, p *principal) error {
	list, err := c.st.ListConsoleSessions(r.Context(), p.user.ID)
	if err != nil {
		return err
	}
	now := c.now()
	out := []sessionView{}
	for _, s := range list {
		if !c.sessions.live(s, now) {
			continue
		}
		out = append(out, sessionView{ID: s.ID, CreatedAt: s.CreatedAt, LastSeenAt: s.LastSeenAt,
			UserAgent: s.UserAgent, IP: s.IP, Current: s.ID == p.session.ID})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (c *Console) revokeSession(w http.ResponseWriter, r *http.Request, p *principal) error {
	id := r.PathValue("id")
	s, err := c.st.GetConsoleSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && s.UserID != p.user.ID) {
		return notFound("no such session")
	}
	if err != nil {
		return err
	}
	if err := c.sessions.revoke(r.Context(), id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if id == p.session.ID {
		clearSessionCookie(w, r)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
