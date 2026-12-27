package console

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/store"
)

// Single sign-on through an OpenID Connect provider such as authentik
// (console.sso): authorization code flow with PKCE. The provider proves who
// is signing in; the console keeps its own sessions and roles.

const (
	ssoLoginPath    = "/api/auth/sso/login"
	ssoCallbackPath = "/api/auth/sso/callback"
	ssoFlowCookie   = "krems3_sso"
	ssoFlowTTL      = 10 * time.Minute
	ssoHTTPTimeout  = 10 * time.Second
)

// Codes the UI turns into a message (/?sso=<code>).
const (
	ssoUnavailable   = "unavailable"
	ssoExpired       = "expired"
	ssoFailed        = "failed"
	ssoDenied        = "denied"
	ssoUsernameTaken = "username-taken"
	ssoIdentityTaken = "identity-taken"
	ssoLinked        = "linked"
)

// ssoPolicy sums up who single sign-on lets in as what. Sessions remember it,
// so changing the provider or the groups, or turning single sign-on off, ends
// the sessions it opened before.
func ssoPolicy(cfg config.SSO) string {
	if !cfg.Enabled() {
		return ""
	}
	raw, _ := json.Marshal([]any{cfg.Issuer, cfg.ClientID, cfg.AdminGroups, cfg.ViewerGroups}) // strings always marshal
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type sso struct {
	cfg  config.SSO
	base *url.URL // scheme and host of the console
	now  func() time.Time
	key  []byte // signs flow cookies; a restart only drops sign-ins in progress

	mu       sync.Mutex
	provider *oidc.Provider
}

// newSSO returns nil when single sign-on is not configured.
func newSSO(cfg config.SSO, now func() time.Time) *sso {
	if !cfg.Enabled() {
		return nil
	}
	u, err := url.Parse(cfg.ConsoleURL) // config has validated it
	if err != nil {
		return nil
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails since Go 1.24
	return &sso{cfg: cfg, base: &url.URL{Scheme: u.Scheme, Host: u.Host}, now: now, key: key}
}

func (a *sso) url(path string) string {
	u := *a.base
	u.Path = path
	return u.String()
}

// client discovers the provider on first use and remembers it once it has
// answered, so a provider that is down never keeps the console from starting.
func (a *sso) client() (*oauth2.Config, *oidc.Provider, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider == nil {
		// The provider keeps this context to refresh its signing keys later,
		// so the limit sits on the HTTP client instead of the context.
		ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: ssoHTTPTimeout})
		p, err := oidc.NewProvider(ctx, a.cfg.Issuer)
		if err != nil {
			return nil, nil, err
		}
		a.provider = p
	}
	return &oauth2.Config{
		ClientID: a.cfg.ClientID, ClientSecret: a.cfg.ClientSecret,
		Endpoint: a.provider.Endpoint(), RedirectURL: a.url(ssoCallbackPath),
		Scopes: []string{oidc.ScopeOpenID, "profile"},
	}, a.provider, nil
}

// roleFor maps provider groups to a console role; "" means no access.
func (a *sso) roleFor(groups []string) string {
	in := func(allowed []string) bool {
		return slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(allowed, g) })
	}
	switch {
	case in(a.cfg.AdminGroups):
		return store.RoleAdmin
	case in(a.cfg.ViewerGroups):
		return store.RoleViewer
	}
	return ""
}

// ssoFlow is one sign-in in progress. It lives in a signed cookie, so only
// the browser that started it can finish it.
type ssoFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	LinkUser int64  `json:"l,omitempty"` // connecting this account instead of signing in
	Expires  int64  `json:"e"`           // unix ms
}

func (a *sso) mac(payload string) []byte {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// begin stores a new flow in the browser and returns the provider's sign-in
// address.
func (a *sso) begin(w http.ResponseWriter, linkUser int64) (string, error) {
	client, _, err := a.client()
	if err != nil {
		return "", err
	}
	flow := ssoFlow{State: rand.Text(), Nonce: rand.Text(), Verifier: oauth2.GenerateVerifier(),
		LinkUser: linkUser, Expires: a.now().Add(ssoFlowTTL).UnixMilli()}
	raw, err := json.Marshal(flow)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	a.setFlowCookie(w, payload+"."+base64.RawURLEncoding.EncodeToString(a.mac(payload)), int(ssoFlowTTL/time.Second))
	return client.AuthCodeURL(flow.State, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier)), nil
}

func (a *sso) setFlowCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: ssoFlowCookie, Value: value, Path: ssoCallbackPath, MaxAge: maxAge,
		HttpOnly: true, Secure: a.base.Scheme == "https", SameSite: http.SameSiteLaxMode,
	})
}

func (a *sso) flowFrom(r *http.Request) (*ssoFlow, error) {
	cookie, err := r.Cookie(ssoFlowCookie)
	if err != nil {
		return nil, err
	}
	payload, sig, _ := strings.Cut(cookie.Value, ".")
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(mac, a.mac(payload)) {
		return nil, errors.New("the flow cookie is not ours")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	var flow ssoFlow
	if err := json.Unmarshal(raw, &flow); err != nil {
		return nil, err
	}
	if a.now().UnixMilli() > flow.Expires {
		return nil, errors.New("the flow has expired")
	}
	if subtle.ConstantTimeCompare([]byte(flow.State), []byte(r.URL.Query().Get("state"))) != 1 {
		return nil, errors.New("state does not match")
	}
	return &flow, nil
}

// ssoIdentity is what the console reads from a verified ID token.
type ssoIdentity struct {
	Issuer   string   `json:"-"`
	Subject  string   `json:"-"`
	Username string   `json:"preferred_username"`
	Name     string   `json:"name"`
	Groups   []string `json:"groups"`
}

func (a *sso) redeem(ctx context.Context, flow *ssoFlow, code string) (*ssoIdentity, error) {
	client, provider, err := a.client()
	if err != nil {
		return nil, err
	}
	ctx = oidc.ClientContext(ctx, &http.Client{Timeout: ssoHTTPTimeout})
	token, err := client.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return nil, fmt.Errorf("exchange code: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := provider.Verifier(&oidc.Config{ClientID: a.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("verify id token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(flow.Nonce)) != 1 {
		return nil, errors.New("nonce does not match")
	}
	id := &ssoIdentity{}
	if err := idToken.Claims(id); err != nil {
		return nil, fmt.Errorf("read claims: %w", err)
	}
	id.Issuer, id.Subject = idToken.Issuer, idToken.Subject
	return id, nil
}

var errNoSSO = notFound("single sign-on is not configured")

// authMethods tells the sign-in page which ways in there are.
func (c *Console) authMethods(w http.ResponseWriter, r *http.Request, _ *principal) error {
	name := ""
	if c.sso != nil {
		name = c.sso.cfg.Name
	}
	writeJSON(w, http.StatusOK, map[string]string{"sso": name})
	return nil
}

func ssoDone(w http.ResponseWriter, r *http.Request, code string) {
	target := "/"
	if code != "" {
		target += "?sso=" + code
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (c *Console) ssoLogin(w http.ResponseWriter, r *http.Request, _ *principal) error {
	if c.sso == nil {
		return errNoSSO
	}
	// The provider sends people back to the console URL. Someone who opened
	// the console at another address has to start there, or the flow cookie
	// would belong to the wrong host.
	if !strings.EqualFold(r.Host, c.sso.base.Host) {
		http.Redirect(w, r, c.sso.url(ssoLoginPath), http.StatusFound)
		return nil
	}
	target, err := c.sso.begin(w, 0)
	if err != nil {
		c.log.Warn("console: single sign-on is unavailable", "err", err)
		ssoDone(w, r, ssoUnavailable)
		return nil
	}
	http.Redirect(w, r, target, http.StatusFound)
	return nil
}

// ssoLink starts connecting an identity to the signed-in account. It is a
// POST, which the CSRF header guards, so another site cannot start it. It asks
// for the password: an identity is a lasting way in, which someone at a
// borrowed browser must not be able to add.
func (c *Console) ssoLink(w http.ResponseWriter, r *http.Request, p *principal) error {
	if c.sso == nil {
		return errNoSSO
	}
	if !strings.EqualFold(r.Host, c.sso.base.Host) {
		return conflict("open the console at " + c.sso.url("") + " to connect your account")
	}
	var req struct {
		Current string `json:"current_password"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	if _, err := c.confirmPassword(r, p, req.Current); err != nil {
		return err
	}
	target, err := c.sso.begin(w, p.user.ID)
	if err != nil {
		c.log.Warn("console: single sign-on is unavailable", "err", err)
		return errorf(http.StatusBadGateway, "sso_unavailable", c.sso.cfg.Name+" did not answer; try again shortly")
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": target})
	return nil
}

func (c *Console) ssoUnlink(w http.ResponseWriter, r *http.Request, p *principal) error {
	u, err := c.st.GetConsoleUser(r.Context(), p.user.ID)
	if err != nil {
		return err
	}
	if u.PasswordHash == "" {
		return conflict("this account has no password, so single sign-on is its only way in")
	}
	if err := c.st.UnlinkConsoleIdentity(r.Context(), u.ID); err != nil {
		return err
	}
	// Whoever came in through it is logged out; this browser stays.
	if err := c.sessions.revokeUser(r.Context(), u.ID, p.session.ID); err != nil {
		return err
	}
	c.sessions.forgetUser(u.ID)
	c.log.Info("console: single sign-on disconnected", "username", u.Username)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (c *Console) ssoCallback(w http.ResponseWriter, r *http.Request, _ *principal) error {
	if c.sso == nil {
		return errNoSSO
	}
	flow, err := c.sso.flowFrom(r)
	c.sso.setFlowCookie(w, "", -1) // one use
	if err != nil {
		ssoDone(w, r, ssoExpired)
		return nil
	}
	fail := func(username, code string, err error) error {
		c.log.Warn("console: single sign-on refused", "username", username, "ip", clientIP(r), "reason", code, "err", err)
		ssoDone(w, r, code)
		return nil
	}
	if reason := r.URL.Query().Get("error"); reason != "" {
		return fail("", ssoDenied, fmt.Errorf("the provider answered %q", reason))
	}
	id, err := c.sso.redeem(r.Context(), flow, r.URL.Query().Get("code"))
	if err != nil {
		return fail("", ssoFailed, err)
	}
	if flow.LinkUser != 0 {
		return c.finishLink(w, r, flow.LinkUser, id)
	}
	u, code, err := c.userForIdentity(r.Context(), id)
	if err != nil {
		return fail(id.Username, code, err)
	}
	if err := c.openSession(w, r, u, c.sessions.ssoPolicy); err != nil {
		return fail(u.Username, ssoFailed, err)
	}
	ssoDone(w, r, "")
	return nil
}

func (c *Console) finishLink(w http.ResponseWriter, r *http.Request, userID int64, id *ssoIdentity) error {
	// Whoever started linking must still be the one signed in.
	cookie, err := r.Cookie(CookieName)
	if err != nil {
		ssoDone(w, r, ssoExpired)
		return nil
	}
	p, err := c.sessions.verify(r.Context(), cookie.Value)
	if err != nil || p.user.ID != userID {
		ssoDone(w, r, ssoExpired)
		return nil
	}
	err = c.st.LinkConsoleIdentity(r.Context(), userID, id.Issuer, id.Subject)
	if err == nil { // it may have replaced an identity others signed in with
		err = c.sessions.revokeUser(r.Context(), userID, p.session.ID)
	}
	c.sessions.forgetUser(userID)
	switch {
	case errors.Is(err, store.ErrIdentityTaken):
		ssoDone(w, r, ssoIdentityTaken)
	case err != nil:
		c.log.Error("console: linking an identity", "username", p.user.Username, "err", err)
		ssoDone(w, r, ssoFailed)
	default:
		c.log.Info("console: single sign-on connected", "username", p.user.Username)
		ssoDone(w, r, ssoLinked)
	}
	return nil
}

var usernameUnsafe = regexp.MustCompile(`[^a-z0-9._@-]+`)

// userForIdentity finds or creates the account for a verified identity.
//
// An account with a password was made in the console, so its role stays what
// an admin set there. An account made here follows the provider's groups at
// every sign-in and loses its sessions once no group gives access. A
// username that already exists is never taken over: its owner signs in with
// the password and connects the identity from the account window.
func (c *Console) userForIdentity(ctx context.Context, id *ssoIdentity) (u *store.ConsoleUser, code string, err error) {
	role := c.sso.roleFor(id.Groups)
	errDenied := errors.New("in no group with access")
	u, err = c.st.GetConsoleUserByIdentity(ctx, id.Issuer, id.Subject)
	switch {
	case err == nil && u.PasswordHash != "":
		return u, "", nil
	case err == nil && role == "":
		if err := c.sessions.revokeUser(ctx, u.ID, ""); err != nil {
			return nil, ssoFailed, err
		}
		return nil, ssoDenied, errDenied
	case err == nil:
		if u.Role != role {
			if u, err = c.st.UpdateConsoleUser(ctx, u.ID, store.ConsoleUserChange{Role: &role}); err != nil {
				return nil, ssoFailed, fmt.Errorf("update role: %w", err)
			}
			c.sessions.forgetUser(u.ID)
		}
		return u, "", nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, ssoFailed, err
	case role == "":
		return nil, ssoDenied, errDenied
	}

	username := strings.TrimLeft(usernameUnsafe.ReplaceAllString(normalizeUsername(id.Username), "-"), "._@-")
	if !usernameOK(username) {
		return nil, ssoFailed, fmt.Errorf("username %q cannot be used", id.Username)
	}
	name := id.Name
	if len(name) > maxDisplayName {
		name = username
	}
	u = &store.ConsoleUser{Username: username, DisplayName: name, Role: role}
	err = c.st.CreateConsoleUserWithIdentity(ctx, u, id.Issuer, id.Subject)
	if errors.Is(err, store.ErrConflict) {
		return nil, ssoUsernameTaken, err
	}
	if err != nil {
		return nil, ssoFailed, fmt.Errorf("create account: %w", err)
	}
	c.log.Info("console: account created by single sign-on", "username", u.Username, "role", u.Role)
	return u, "", nil
}
