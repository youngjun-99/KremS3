package console_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/youngjun-99/krems3/internal/console"
)

func TestBootstrapDefaultAdmin(t *testing.T) {
	forEachDB(t, opts{freshAdmin: true}, func(t *testing.T, h *harness) {
		first := h.firstPassword()
		if len(first) < 20 {
			t.Fatalf("first password %q", first)
		}
		h.client().expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "admin"})
		c, u := h.login("admin", first)
		if u.Username != "admin" || u.Role != "admin" || !u.MustChangePassword || u.LastLoginAt == 0 {
			t.Fatalf("bootstrap admin %+v", u)
		}
		// Only me, logout and the password change work until it changes.
		c.expectErr(403, "password_change_required", "GET", "/api/overview", nil)
		c.expectErr(403, "password_change_required", "GET", "/api/sessions", nil)
		c.expectErr(403, "password_change_required", "GET", "/api/users", nil)
		c.expectErr(403, "password_change_required", "PUT", "/api/object?bucket=images&key=a", "x")
		var me user
		c.expect(200, "GET", "/api/auth/me", nil).decode(t, &me)
		if !me.MustChangePassword {
			t.Fatalf("me %+v", me)
		}
		c.expectErr(400, "invalid", "POST", "/api/users/me/password", map[string]string{"current_password": first, "new_password": "short"})
		c.expectErr(400, "invalid", "POST", "/api/users/me/password", map[string]string{"current_password": "wrong", "new_password": "long enough now"})
		c.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": first, "new_password": "long enough now"})
		c.expect(200, "GET", "/api/auth/me", nil).decode(t, &me)
		if me.MustChangePassword {
			t.Fatalf("still must change: %+v", me)
		}
		c.expect(200, "GET", "/api/overview", nil)

		// A restart does not create another admin, and the first password is gone.
		h.newConsole()
		if n, err := h.app.Store.CountConsoleUsers(context.Background()); err != nil || n != 1 {
			t.Fatalf("users after restart: %d %v", n, err)
		}
		h.client().expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": first})
		h.login("admin", "long enough now")
	})
}

// The first account renames itself after the forced password change,
// the way dotgan's account menu does it.
func TestRenameMe(t *testing.T) {
	forEachDB(t, opts{freshAdmin: true}, func(t *testing.T, h *harness) {
		first := h.firstPassword()
		c, _ := h.login("admin", first)
		c.expectErr(403, "password_change_required", "PATCH", "/api/users/me", map[string]string{"username": "yj"})
		c.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": first, "new_password": "long enough now"})

		var me user
		c.expect(200, "PATCH", "/api/users/me", map[string]string{"username": "  YJ.Ro "}).decode(t, &me)
		if me.Username != "yj.ro" || me.Role != "admin" || me.DisplayName != "Administrator" || me.MustChangePassword {
			t.Fatalf("renamed %+v", me)
		}
		// The session survives the rename and sees the new name.
		c.expect(200, "GET", "/api/auth/me", nil).decode(t, &me)
		if me.Username != "yj.ro" {
			t.Fatalf("me after rename %+v", me)
		}
		c.expect(200, "GET", "/api/users", nil)
		h.client().expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "long enough now"})
		h.login("yj.ro", "long enough now")

		c.expect(200, "PATCH", "/api/users/me", map[string]string{"display_name": "노영준"}).decode(t, &me)
		if me.Username != "yj.ro" || me.DisplayName != "노영준" {
			t.Fatalf("display name %+v", me)
		}
		c.expect(200, "PATCH", "/api/users/me", map[string]string{"username": "yj.ro"}) // unchanged is fine
		c.expect(200, "PATCH", "/api/users/me", map[string]string{})
		c.expectErr(400, "invalid", "PATCH", "/api/users/me", map[string]string{"username": "bad name"})
		c.expectErr(400, "invalid", "PATCH", "/api/users/me", map[string]string{"username": ""})
		c.expectErr(400, "invalid", "PATCH", "/api/users/me", map[string]string{"display_name": strings.Repeat("x", 257)})
		c.expectErr(400, "invalid", "PATCH", "/api/users/me", map[string]string{"role": "viewer"})
		c.expectErr(403, "forbidden", "PATCH", "/api/users/me", map[string]string{"username": "x"}, console.CSRFHeader, "0")

		// Names stay unique; a viewer may rename itself but not take a taken one.
		c.expect(201, "POST", "/api/users", map[string]string{"username": "bob", "role": "viewer", "password": "12345678"})
		bob, _ := h.login("bob", "12345678")
		bob.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": "12345678", "new_password": "bob-password"})
		bob.expectErr(409, "conflict", "PATCH", "/api/users/me", map[string]string{"username": "YJ.RO"})
		bob.expect(200, "PATCH", "/api/users/me", map[string]string{"username": "robert"}).decode(t, &me)
		if me.Username != "robert" || me.Role != "viewer" {
			t.Fatalf("viewer renamed %+v", me)
		}
		c.expectErr(409, "conflict", "PATCH", "/api/users/me", map[string]string{"username": "robert"})
		h.login("robert", "bob-password")
	})
}

func TestLoginLogoutMe(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		anon := h.client()
		anon.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
		anon.expectErr(401, "unauthorized", "GET", "/api/overview", nil)
		anon.expectErr(401, "unauthorized", "POST", "/api/auth/logout", nil)
		anon.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "nope"})
		anon.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "nobody", "password": "nope"})
		anon.expectErr(400, "invalid", "POST", "/api/auth/login", "{not json")
		anon.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil, "Cookie", console.CookieName+"=forged")

		c := h.client()
		r := c.expect(200, "POST", "/api/auth/login", map[string]string{"username": " ADMIN ", "password": adminPassword})
		var u user
		r.decode(t, &u)
		if u.Username != "admin" || u.ID == 0 || u.CreatedAt == 0 || u.LastLoginAt == 0 {
			t.Fatalf("login user %+v", u)
		}
		cookie := sessionCookie(t, r)
		if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Secure ||
			cookie.MaxAge != int((7*24*time.Hour)/time.Second) {
			t.Fatalf("cookie %+v", cookie)
		}
		var me user
		c.expect(200, "GET", "/api/auth/me", nil).decode(t, &me)
		if me != u {
			t.Fatalf("me %+v, login said %+v", me, u)
		}

		// The database holds only the token's hash.
		var list []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		}
		c.expect(200, "GET", "/api/sessions", nil).decode(t, &list)
		sum := sha256.Sum256([]byte(cookie.Value))
		if len(list) != 1 || !list[0].Current || list[0].ID != hex.EncodeToString(sum[:]) || list[0].ID == cookie.Value {
			t.Fatalf("sessions %+v", list)
		}

		r = c.expect(204, "POST", "/api/auth/logout", nil)
		if cookie := sessionCookie(t, r); cookie.MaxAge >= 0 {
			t.Fatalf("logout left the cookie: %+v", cookie)
		}
		c.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
		// The token is dead server side too, not just forgotten by the browser.
		anon.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil, "Cookie", console.CookieName+"="+cookie.Value)
	})
}

func sessionCookie(t *testing.T, r result) *http.Cookie {
	t.Helper()
	for _, c := range (&http.Response{Header: r.header}).Cookies() {
		if c.Name == console.CookieName {
			return c
		}
	}
	t.Fatalf("no %s cookie in %v", console.CookieName, r.header)
	return nil
}

func TestLoginThrottle(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.client()
		for i := 0; i < 5; i++ {
			c.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "guess" + strconv.Itoa(i)})
		}
		r := c.expect(429, "POST", "/api/auth/login", map[string]string{"username": "admin", "password": adminPassword})
		if r.code(t) != "slow_down" || r.header.Get("Retry-After") == "" {
			t.Fatalf("throttled: %v %s", r.header, r.body)
		}
		// Unknown usernames are throttled the same way; others are not affected.
		for i := 0; i < 5; i++ {
			c.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "ghost", "password": "x"})
		}
		c.expectErr(429, "slow_down", "POST", "/api/auth/login", map[string]string{"username": "ghost", "password": "x"})

		h.clock.advance(16 * time.Minute)
		h.login("admin", adminPassword)
		// A success clears the count.
		for i := 0; i < 4; i++ {
			c.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "guess"})
		}
		h.login("admin", adminPassword)
		c.expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "guess"})
	})
}

func TestCSRFHeader(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.client()
		c.noCSRF = true
		c.expectErr(403, "forbidden", "POST", "/api/auth/login", map[string]string{"username": "admin", "password": adminPassword})
		c.expect(200, "POST", "/api/auth/login", map[string]string{"username": "admin", "password": adminPassword}, console.CSRFHeader, "1")
		c.expect(200, "GET", "/api/overview", nil) // reads need no header
		c.expectErr(403, "forbidden", "PUT", "/api/object?bucket=images&key=a.txt", "data")
		c.expectErr(403, "forbidden", "POST", "/api/users", map[string]string{"username": "x", "role": "viewer", "password": "12345678"})
		c.expectErr(403, "forbidden", "POST", "/api/auth/logout", nil)
		c.expectErr(403, "forbidden", "PUT", "/api/object?bucket=images&key=a.txt", "data", console.CSRFHeader, "true")
		c.expect(201, "PUT", "/api/object?bucket=images&key=a.txt", "data", console.CSRFHeader, "1")
		c.expect(204, "POST", "/api/auth/logout", nil, console.CSRFHeader, "1")
	})
}

func TestViewerRole(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		admin := h.admin()
		admin.expect(201, "PUT", "/api/object?bucket=images&key=a.txt", "hello", "Content-Type", "text/plain")
		var created user
		admin.expect(201, "POST", "/api/users", map[string]string{"username": "eve", "display_name": "Eve", "role": "viewer", "password": "first-password"}).decode(t, &created)
		if !created.MustChangePassword || created.Role != "viewer" || created.LastLoginAt != 0 {
			t.Fatalf("created %+v", created)
		}
		v, _ := h.login("eve", "first-password")
		v.expectErr(403, "password_change_required", "GET", "/api/overview", nil)
		v.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": "first-password", "new_password": "eve-password"})

		for _, path := range []string{"/api/overview", "/api/buckets", "/api/objects?bucket=images", "/api/object?bucket=images&key=a.txt",
			"/api/uploads", "/api/jobs?state=dead", "/api/sessions", "/api/auth/me"} {
			v.expect(200, "GET", path, nil)
		}
		if got := v.expect(200, "GET", "/api/object/download?bucket=images&key=a.txt", nil); string(got.body) != "hello" {
			t.Fatalf("viewer download %q", got.body)
		}
		v.expectErr(403, "forbidden", "GET", "/api/users", nil)
		v.expectErr(403, "forbidden", "GET", "/api/config", nil)
		v.expectErr(403, "forbidden", "POST", "/api/users", map[string]string{"username": "x", "role": "admin", "password": "12345678"})
		v.expectErr(403, "forbidden", "PATCH", "/api/users/"+strconv.FormatInt(created.ID, 10), map[string]string{"role": "admin"})
		v.expectErr(403, "forbidden", "DELETE", "/api/users/1", nil)
		v.expectErr(403, "forbidden", "PUT", "/api/object?bucket=images&key=b.txt", "x")
		v.expectErr(403, "forbidden", "DELETE", "/api/object?bucket=images&key=a.txt", nil)
		v.expectErr(403, "forbidden", "POST", "/api/objects/delete", map[string]any{"bucket": "images", "keys": []string{"a.txt"}})
		v.expectErr(403, "forbidden", "DELETE", "/api/uploads/x", nil)
		v.expectErr(403, "forbidden", "POST", "/api/jobs/dead/1/retry", nil)
		v.expectErr(403, "forbidden", "DELETE", "/api/jobs/dead/1", nil)
		admin.expect(200, "GET", "/api/object?bucket=images&key=a.txt", nil) // still there

		// Promotion takes effect at once, without logging in again.
		admin.expect(200, "PATCH", "/api/users/"+strconv.FormatInt(created.ID, 10), map[string]string{"role": "admin"})
		v.expect(200, "GET", "/api/users", nil)
		v.expect(204, "POST", "/api/auth/logout", nil)
	})
}

func TestUsersCRUD(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		admin := h.admin()
		var me user
		admin.expect(200, "GET", "/api/auth/me", nil).decode(t, &me)

		admin.expectErr(409, "conflict", "POST", "/api/users", map[string]string{"username": "Admin", "role": "viewer", "password": "12345678"})
		admin.expectErr(400, "invalid", "POST", "/api/users", map[string]string{"username": "bad name", "role": "viewer", "password": "12345678"})
		admin.expectErr(400, "invalid", "POST", "/api/users", map[string]string{"username": "bob", "role": "root", "password": "12345678"})
		admin.expectErr(400, "invalid", "POST", "/api/users", map[string]string{"username": "bob", "role": "viewer", "password": "1234567"})
		admin.expectErr(400, "invalid", "POST", "/api/users", map[string]string{"username": "bob", "role": "viewer", "password": strings.Repeat("x", 73)})
		admin.expectErr(400, "invalid", "POST", "/api/users", map[string]any{"username": "bob", "role": "viewer", "password": "12345678", "email": "x"})

		var bob user
		admin.expect(201, "POST", "/api/users", map[string]string{"username": "bob", "display_name": "Bob", "role": "viewer", "password": "12345678"}).decode(t, &bob)
		var list []user
		admin.expect(200, "GET", "/api/users", nil).decode(t, &list)
		if len(list) != 2 || list[0].Username != "admin" || list[1] != bob {
			t.Fatalf("users %+v", list)
		}
		bobPath := "/api/users/" + strconv.FormatInt(bob.ID, 10)
		mePath := "/api/users/" + strconv.FormatInt(me.ID, 10)

		var got user
		admin.expect(200, "PATCH", bobPath, map[string]any{"display_name": "Robert", "must_change_password": false}).decode(t, &got)
		if got.DisplayName != "Robert" || got.MustChangePassword || got.Role != "viewer" {
			t.Fatalf("patched %+v", got)
		}
		admin.expectErr(400, "invalid", "PATCH", bobPath, map[string]string{"role": "owner"})
		admin.expectErr(400, "invalid", "PATCH", bobPath, map[string]string{"password": "short"})
		admin.expectErr(404, "not_found", "PATCH", "/api/users/999999", map[string]string{"display_name": "x"})
		admin.expectErr(404, "not_found", "PATCH", "/api/users/abc", map[string]string{"display_name": "x"})

		// The only admin can neither demote nor delete itself.
		admin.expectErr(409, "conflict", "PATCH", mePath, map[string]string{"role": "viewer"})
		admin.expectErr(409, "conflict", "DELETE", mePath, nil)

		// Setting bob's password logs bob out everywhere.
		bobClient, _ := h.login("bob", "12345678")
		bobClient.expect(200, "GET", "/api/overview", nil)
		admin.expect(200, "PATCH", bobPath, map[string]any{"password": "new-password", "must_change_password": true}).decode(t, &got)
		if !got.MustChangePassword {
			t.Fatalf("patched %+v", got)
		}
		bobClient.expectErr(401, "unauthorized", "GET", "/api/overview", nil)
		h.client().expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "bob", "password": "12345678"})
		bobClient, _ = h.login("bob", "new-password")
		bobClient.expectErr(403, "password_change_required", "GET", "/api/overview", nil)

		// With a second admin, the first may step down; then it can no longer manage users.
		admin.expect(200, "PATCH", bobPath, map[string]string{"role": "admin"})
		admin.expect(200, "PATCH", mePath, map[string]string{"role": "viewer"})
		admin.expectErr(403, "forbidden", "GET", "/api/users", nil)

		bobClient.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": "new-password", "new_password": "bob-password"})
		bobClient.expect(204, "DELETE", mePath, nil)
		bobClient.expectErr(404, "not_found", "DELETE", mePath, nil)
		admin.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil) // its sessions went with it
		bobClient.expectErr(409, "conflict", "DELETE", bobPath, nil)
		bobClient.expect(200, "GET", "/api/users", nil).decode(t, &list)
		if len(list) != 1 || list[0].Username != "bob" {
			t.Fatalf("users %+v", list)
		}
	})
}

func TestSessions(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		a := h.admin()
		b := h.admin()
		type session struct {
			ID         string `json:"id"`
			CreatedAt  int64  `json:"created_at"`
			LastSeenAt int64  `json:"last_seen_at"`
			UserAgent  string `json:"user_agent"`
			IP         string `json:"ip"`
			Current    bool   `json:"current"`
		}
		var list []session
		a.expect(200, "GET", "/api/sessions", nil).decode(t, &list)
		if len(list) != 2 {
			t.Fatalf("sessions %+v", list)
		}
		var other session
		for _, s := range list {
			if s.CreatedAt == 0 || s.LastSeenAt == 0 || s.UserAgent == "" || s.IP != "127.0.0.1" || len(s.ID) != 64 {
				t.Fatalf("session %+v", s)
			}
			if !s.Current {
				other = s
			}
		}
		if other.ID == "" {
			t.Fatalf("no other session in %+v", list)
		}

		// Someone else's sessions are invisible and cannot be revoked.
		v, _ := h.newUser(a, "viewer", "viewer")
		var vs []session
		v.expect(200, "GET", "/api/sessions", nil).decode(t, &vs)
		if len(vs) != 1 || !vs[0].Current {
			t.Fatalf("viewer sessions %+v", vs)
		}
		v.expectErr(404, "not_found", "DELETE", "/api/sessions/"+other.ID, nil)
		a.expectErr(404, "not_found", "DELETE", "/api/sessions/"+vs[0].ID, nil)
		a.expectErr(404, "not_found", "DELETE", "/api/sessions/nope", nil)

		a.expect(204, "DELETE", "/api/sessions/"+other.ID, nil)
		b.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
		a.expect(200, "GET", "/api/auth/me", nil)

		// Changing the password ends every other session.
		c := h.admin()
		a.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": adminPassword, "new_password": "another password"})
		c.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
		a.expect(200, "GET", "/api/auth/me", nil)
		v.expect(200, "GET", "/api/auth/me", nil) // other users are untouched

		// Revoking the current session logs out.
		a.expect(200, "GET", "/api/sessions", nil).decode(t, &list)
		a.expect(204, "DELETE", "/api/sessions/"+list[0].ID, nil)
		a.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
	})
}

func TestSessionExpiry(t *testing.T) {
	forEachDB(t, opts{extra: "console: {session_idle: 1h, session_max: 3h}\n"}, func(t *testing.T, h *harness) {
		c := h.admin()
		for i := 0; i < 3; i++ { // used every 50 minutes: idle never runs out...
			h.clock.advance(50 * time.Minute)
			c.expect(200, "GET", "/api/auth/me", nil)
		}
		h.clock.advance(50 * time.Minute) // ...but 3h20m after login it is over
		c.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)

		c = h.admin()
		h.clock.advance(61 * time.Minute)
		c.expectErr(401, "unauthorized", "GET", "/api/auth/me", nil)
		var list []any
		h.admin().expect(200, "GET", "/api/sessions", nil).decode(t, &list)
		if len(list) != 1 {
			t.Fatalf("expired sessions listed: %v", list)
		}
	})
}

func TestUnknownRoutesAndUI(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		c.expectErr(404, "not_found", "GET", "/api/nope", nil)
		c.expectErr(404, "not_found", "DELETE", "/api/overview", nil)
		if r := c.expect(200, "GET", "/healthz", nil); string(r.body) != "ok" {
			t.Fatalf("healthz %q", r.body)
		}
		for _, p := range []string{"/", "/objects/images/photos", "/users"} {
			r := c.expect(200, "GET", p, nil)
			if !strings.Contains(string(r.body), "<title>krems3</title>") || r.header.Get("X-Frame-Options") != "DENY" {
				t.Fatalf("%s: %v %s", p, r.header, r.body)
			}
		}
		if r := c.expect(200, "GET", "/assets/app-1a2b.js", nil); !strings.Contains(r.header.Get("Cache-Control"), "immutable") {
			t.Fatalf("asset cache: %v", r.header)
		}
		if r := c.expect(200, "GET", "/api/overview", nil); r.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("api cache: %v", r.header)
		}
	})
}

func TestTokensAreUnguessable(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		seen := map[string]bool{}
		for i := 0; i < 5; i++ {
			c := h.client()
			r := c.expect(200, "POST", "/api/auth/login", map[string]string{"username": "admin", "password": adminPassword})
			tok := sessionCookie(t, r).Value
			if len(tok) < 40 || seen[tok] {
				t.Fatalf("token %q", tok)
			}
			seen[tok] = true
		}
	})
}
