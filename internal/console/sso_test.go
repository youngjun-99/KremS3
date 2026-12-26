package console_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/youngjun-99/krems3/internal/console"
	"github.com/youngjun-99/krems3/internal/store"
)

// fakeIDP is an OpenID Connect provider that signs in whoever claims says.
type fakeIDP struct {
	*httptest.Server
	claims    map[string]any
	challenge string // code_challenge of the last authorization request
	nonce     string
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "test"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeIDP{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/authorize", "token_endpoint": idp.URL + "/token",
			"jwks_uri": idp.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "test", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != idp.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims := map[string]any{"iss": idp.URL, "aud": "console", "nonce": idp.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
		maps.Copy(claims, idp.claims)
		raw, _ := json.Marshal(claims)
		jws, err := signer.Sign(raw)
		if err != nil {
			t.Error(err)
			return
		}
		signed, _ := jws.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": signed})
	})
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

// authorize plays the provider's part: it reads the authorization address
// and returns the state to send back.
func (idp *fakeIDP) authorize(t *testing.T, location string) string {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if !strings.HasPrefix(location, idp.URL+"/authorize") || q.Get("code_challenge_method") != "S256" ||
		q.Get("redirect_uri") != "https://console.test/api/auth/sso/callback" {
		t.Fatalf("authorization url = %s", location)
	}
	idp.challenge, idp.nonce = q.Get("code_challenge"), q.Get("nonce")
	return q.Get("state")
}

func sqliteDSN(t *testing.T) string { return "sqlite:" + filepath.Join(t.TempDir(), "console.db") }

func ssoOpts(idp *fakeIDP) opts {
	return opts{extra: fmt.Sprintf(`
console:
  sso:
    name: authentik
    issuer: %q
    client_id: console
    client_secret: idp-secret
    console_url: https://console.test/
    admin_groups: [authentik Admins]
    viewer_groups: [staff]
`, idp.URL)}
}

// visit makes a request at the console's public address.
func (h *harness) visit(method, target string, cookies ...*http.Cookie) *http.Response {
	r := httptest.NewRequest(method, target, nil)
	r.Header.Set(console.CSRFHeader, "1")
	for _, c := range cookies {
		if c != nil {
			r.AddCookie(c)
		}
	}
	w := httptest.NewRecorder()
	h.console.ServeHTTP(w, r)
	return w.Result()
}

func cookieNamed(res *http.Response, name string) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

const (
	ssoStart    = "https://console.test/api/auth/sso/login"
	ssoCallback = "https://console.test/api/auth/sso/callback?code=c&state="
	flowCookie  = "krems3_sso"
)

func (h *harness) ssoSignIn(idp *fakeIDP) *http.Response {
	h.t.Helper()
	res := h.visit("GET", ssoStart)
	state := idp.authorize(h.t, res.Header.Get("Location"))
	return h.visit("GET", ssoCallback+state, cookieNamed(res, flowCookie))
}

func wantRefused(t *testing.T, res *http.Response, code string) {
	t.Helper()
	if got := res.Header.Get("Location"); got != "/?sso="+code {
		t.Fatalf("location = %q, want sso=%s", got, code)
	}
	if cookieNamed(res, console.CookieName) != nil {
		t.Fatal("a refused sign-in opened a session")
	}
}

func TestSSOCreatesAccountAndFollowsGroups(t *testing.T) {
	idp := newFakeIDP(t)
	forEachDB(t, ssoOpts(idp), func(t *testing.T, h *harness) {
		ctx := context.Background()
		idp.claims = map[string]any{"sub": "u1", "preferred_username": "Eun Sol", "name": "은솔", "groups": []string{"authentik Admins"}}
		res := h.ssoSignIn(idp)
		cookie := cookieNamed(res, console.CookieName)
		if res.Header.Get("Location") != "/" || cookie == nil || !cookie.HttpOnly {
			t.Fatalf("location = %q cookie = %v", res.Header.Get("Location"), cookie)
		}
		u, err := h.app.Store.GetConsoleUserByName(ctx, "eun-sol")
		if err != nil {
			t.Fatal(err)
		}
		if u.Role != store.RoleAdmin || !u.SSO || u.PasswordHash != "" || u.DisplayName != "은솔" || u.LastLoginAt == 0 {
			t.Fatalf("user = %+v", u)
		}

		// no password: no password sign-in, no unlinking, no forced change
		h.client().expectErr(401, "unauthorized", "POST", "/api/auth/login", map[string]string{"username": "eun-sol", "password": ""})
		if res := h.visit("DELETE", "https://console.test/api/auth/sso/link", cookie); res.StatusCode != 409 {
			t.Fatalf("unlinked the only way in: %d", res.StatusCode)
		}
		h.admin().expectErr(409, "conflict", "PATCH", fmt.Sprintf("/api/users/%d", u.ID), map[string]bool{"must_change_password": true})

		idp.claims["groups"] = []string{"staff"}
		h.ssoSignIn(idp)
		if u, _ = h.app.Store.GetConsoleUser(ctx, u.ID); u.Role != store.RoleViewer {
			t.Fatalf("role = %s, want viewer", u.Role)
		}

		idp.claims["groups"] = []string{"someone else"}
		wantRefused(t, h.ssoSignIn(idp), "denied")
		if res := h.visit("GET", "https://console.test/api/auth/me", cookie); res.StatusCode != 401 {
			t.Fatalf("a session survived losing access: %d", res.StatusCode)
		}
	})
}

func TestSSORefusesUnknownGroupsAndTakenNames(t *testing.T) {
	idp := newFakeIDP(t)
	h := newHarness(t, ssoOpts(idp), sqliteDSN(t))
	idp.claims = map[string]any{"sub": "u1", "preferred_username": "guest"}
	wantRefused(t, h.ssoSignIn(idp), "denied")
	idp.claims = map[string]any{"sub": "u2", "preferred_username": "admin", "groups": []string{"authentik Admins"}}
	wantRefused(t, h.ssoSignIn(idp), "username-taken")
	if n, _ := h.app.Store.CountConsoleUsers(context.Background()); n != 1 {
		t.Fatalf("users = %d, want 1", n)
	}
}

func TestSSOChecksStateNonceAndAudience(t *testing.T) {
	idp := newFakeIDP(t)
	h := newHarness(t, ssoOpts(idp), sqliteDSN(t))
	idp.claims = map[string]any{"sub": "u1", "preferred_username": "dev", "groups": []string{"staff"}}
	res := h.visit("GET", ssoStart)
	state, flow := idp.authorize(t, res.Header.Get("Location")), cookieNamed(res, flowCookie)
	wantRefused(t, h.visit("GET", ssoCallback+state), "expired")
	wantRefused(t, h.visit("GET", ssoCallback+"other", flow), "expired")
	forged := *flow
	forged.Value = "e30" + flow.Value
	wantRefused(t, h.visit("GET", ssoCallback+state, &forged), "expired")

	idp.nonce = "replayed"
	wantRefused(t, h.visit("GET", ssoCallback+state, flow), "failed")
	idp.claims["aud"] = "another-app"
	wantRefused(t, h.ssoSignIn(idp), "failed")

	h.clock.advance(11 * time.Minute)
	wantRefused(t, h.visit("GET", ssoCallback+state, flow), "expired")
}

func TestSSOStartsAtTheConsoleURL(t *testing.T) {
	h := newHarness(t, ssoOpts(newFakeIDP(t)), sqliteDSN(t))
	res := h.visit("GET", "http://192.0.2.10:9001/api/auth/sso/login")
	if got := res.Header.Get("Location"); got != ssoStart {
		t.Fatalf("location = %q", got)
	}
}

func TestSSOLinksAPasswordAccount(t *testing.T) {
	idp := newFakeIDP(t)
	forEachDB(t, ssoOpts(idp), func(t *testing.T, h *harness) {
		h.newUser(h.admin(), "other", store.RoleViewer)
		session := func(name, pw string) *http.Cookie {
			c := h.client()
			c.expect(200, "POST", "/api/auth/login", map[string]string{"username": name, "password": pw})
			u, _ := url.Parse(h.url)
			for _, k := range c.hc.Jar.Cookies(u) {
				if k.Name == console.CookieName {
					return k
				}
			}
			t.Fatal("no session cookie")
			return nil
		}
		owner, other := session("admin", adminPassword), session("other", "other-password")
		idp.claims = map[string]any{"sub": "u1", "preferred_username": "admin"}
		link := func(starter, finisher *http.Cookie) string {
			res := h.visit("POST", "https://console.test/api/auth/sso/link", starter)
			var body struct{ URL string }
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			state := idp.authorize(t, body.URL)
			return h.visit("GET", ssoCallback+state, cookieNamed(res, flowCookie), finisher).Header.Get("Location")
		}
		if got := link(owner, other); got != "/?sso=expired" {
			t.Fatalf("another user finished the link: %q", got)
		}
		if got := link(owner, owner); got != "/?sso=linked" {
			t.Fatalf("location = %q", got)
		}
		if got := link(owner, owner); got != "/?sso=linked" {
			t.Fatalf("linking again: %q", got)
		}
		if got := link(other, other); got != "/?sso=identity-taken" {
			t.Fatalf("location = %q", got)
		}

		// no group is needed, and the console role stays
		if cookieNamed(h.ssoSignIn(idp), console.CookieName) == nil {
			t.Fatal("the linked account could not sign in")
		}
		if u, _ := h.app.Store.GetConsoleUserByName(context.Background(), "admin"); u.Role != store.RoleAdmin || !u.SSO {
			t.Fatalf("user = %+v", u)
		}
		if res := h.visit("DELETE", "https://console.test/api/auth/sso/link", owner); res.StatusCode != 204 {
			t.Fatalf("unlink = %d", res.StatusCode)
		}
		wantRefused(t, h.ssoSignIn(idp), "denied")
	})
}

func TestSSOOff(t *testing.T) {
	h := newHarness(t, opts{}, sqliteDSN(t))
	h.client().expectErr(404, "not_found", "GET", "/api/auth/sso/login", nil)
	if got := string(h.client().expect(200, "GET", "/api/auth/methods", nil).body); !strings.Contains(got, `"sso":""`) {
		t.Fatalf("methods = %s", got)
	}
}

func TestSSOSecretIsMasked(t *testing.T) {
	h := newHarness(t, ssoOpts(newFakeIDP(t)), sqliteDSN(t))
	if got := string(h.admin().expect(200, "GET", "/api/config", nil).body); strings.Contains(got, "idp-secret") || !strings.Contains(got, "client_secret") {
		t.Fatalf("config = %s", got)
	}
}
