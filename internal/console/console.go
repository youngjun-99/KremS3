// Package console is krems3's admin console: a JSON API under /api/ and the
// embedded React UI, served on a listener of its own (console.listen).
//
// Object operations do not reimplement anything: uploads, downloads,
// deletes and aborts are S3 requests sent in process to the gateway's
// Internal handler, so they take the same placement, quota, budget,
// checksum and delete-job path as a client's. Listings and details are read
// from the database, as the gateway itself answers them.
package console

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/console/web"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/store"
	"github.com/youngjun-99/krems3/internal/tier"
)

const (
	// CSRFHeader must accompany every request that is not a GET or HEAD.
	// Browsers only send custom headers cross-origin after a CORS preflight,
	// which the console never grants.
	CSRFHeader = "X-Krems3-Console"

	minPasswordLen = 8
	maxPasswordLen = 72 // bcrypt ignores the rest

	loginMaxFailures = 5
	loginWindow      = 15 * time.Minute

	// Every download is a request on the backend's monthly allowance, which
	// the applications behind the gateway live on. A viewer gets this many a
	// day, and none once only viewerReserve of the allowance is left.
	viewerDownloads = 500
	viewerReserve   = 0.2
)

type Options struct {
	Config    *config.Config
	Store     *store.Store
	Budget    *budget.Budget
	Gateway   *gateway.Server
	Version   string
	StartedAt time.Time
	Logger    *slog.Logger
	WakeJobs  func()             // called after a dead job is put back in the queue
	WakeDrain func()             // called after a backend is marked to be emptied
	Tiering   func() tier.Status // the latest tiering pass

	// For tests.
	BcryptCost int              // bcrypt.DefaultCost when zero
	Now        func() time.Time // time.Now when nil
	UI         http.Handler     // the embedded UI when nil
}

// Console serves the admin console.
type Console struct {
	cfg       *config.Config
	st        *store.Store
	budget    *budget.Budget
	gw        *gateway.Server
	fleet     *fleet.Fleet
	s3        http.Handler // gateway.Internal
	version   string
	started   time.Time
	log       *slog.Logger
	wakeJobs  func()
	wakeDrain func()
	tiering   func() tier.Status
	now       func() time.Time
	cost      int

	sessions  *sessions
	throttle  *throttle
	downloads *throttle // counts what each viewer downloads, by account id
	sso       *sso      // nil when single sign-on is off
	api       *http.ServeMux
	ui        http.Handler

	dummyOnce sync.Once
	dummyHash []byte // compared against for unknown usernames, to equalise timing
}

// New builds the console and creates the first admin account if there is
// none.
func New(ctx context.Context, o Options) (*Console, error) {
	c := &Console{
		cfg: o.Config, st: o.Store, budget: o.Budget, gw: o.Gateway, fleet: o.Gateway.Fleet(), s3: o.Gateway.Internal(),
		version: o.Version, started: o.StartedAt, log: o.Logger, wakeJobs: o.WakeJobs,
		wakeDrain: o.WakeDrain, tiering: o.Tiering,
		now: o.Now, cost: o.BcryptCost, ui: o.UI,
	}
	if c.version == "" {
		c.version = "dev"
	}
	if c.started.IsZero() {
		c.started = time.Now()
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.wakeJobs == nil {
		c.wakeJobs = func() {}
	}
	if c.wakeDrain == nil {
		c.wakeDrain = func() {}
	}
	if c.tiering == nil {
		c.tiering = func() tier.Status { return tier.Status{} }
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.cost == 0 {
		c.cost = bcrypt.DefaultCost
	}
	if c.ui == nil {
		c.ui = web.Handler()
	}
	c.sessions = newSessions(c.st, time.Duration(c.cfg.Console.SessionIdle), time.Duration(c.cfg.Console.SessionMax), c.now, c.log)
	c.throttle = newThrottle(loginMaxFailures, loginWindow, c.now)
	c.downloads = newThrottle(viewerDownloads, 24*time.Hour, c.now)
	c.sessions.ssoPolicy = ssoPolicy(c.cfg.Console.SSO)
	c.sso = newSSO(c.cfg.Console.SSO, c.now)
	if err := c.bootstrap(ctx); err != nil {
		return nil, fmt.Errorf("console: creating the first admin: %w", err)
	}
	c.sessions.gc(ctx)
	c.routes()
	return c, nil
}

// bootstrap creates the account admin on an empty console_users table, with a
// random password that only the log shows. A fixed one would let whoever
// reaches the console first take it over. The account must change its password
// at first login and can then rename
// itself from the account menu (PATCH /api/users/me).
func (c *Console) bootstrap(ctx context.Context) error {
	n, err := c.st.CountConsoleUsers(ctx)
	if err != nil || n > 0 {
		return err
	}
	password := rand.Text()
	hash, err := c.hash(password)
	if err != nil {
		return err
	}
	u := &store.ConsoleUser{Username: "admin", DisplayName: "Administrator", Role: store.RoleAdmin,
		PasswordHash: hash, MustChangePassword: true}
	if err := c.st.CreateConsoleUser(ctx, u); err != nil {
		return err
	}
	c.log.Warn("console: created the first account; it must change its password at first login", "username", u.Username, "password", password)
	return nil
}

// access is who may call a route.
type access int

const (
	public  access = iota // no session needed
	anyone                // any session, even one that still has to change its password
	viewers               // viewers and admins
	admins                // admins only
)

type handlerFunc func(w http.ResponseWriter, r *http.Request, p *principal) error

func (c *Console) routes() {
	mux := http.NewServeMux()
	for _, rt := range []struct {
		pattern string
		who     access
		fn      handlerFunc
	}{
		{"POST /api/auth/login", public, c.login},
		{"GET /api/auth/methods", public, c.authMethods},
		{"GET " + ssoLoginPath, public, c.ssoLogin},
		{"GET " + ssoCallbackPath, public, c.ssoCallback},
		{"POST /api/auth/sso/link", viewers, c.ssoLink},
		{"DELETE /api/auth/sso/link", viewers, c.ssoUnlink},
		{"POST /api/auth/logout", anyone, c.logout},
		{"GET /api/auth/me", anyone, c.me},
		{"POST /api/users/me/password", anyone, c.changePassword},
		{"PATCH /api/users/me", viewers, c.updateMe},
		{"GET /api/sessions", viewers, c.listSessions},
		{"DELETE /api/sessions/{id}", viewers, c.revokeSession},

		{"GET /api/users", admins, c.listUsers},
		{"POST /api/users", admins, c.createUser},
		{"PATCH /api/users/{id}", admins, c.updateUser},
		{"DELETE /api/users/{id}", admins, c.deleteUser},

		{"GET /api/overview", viewers, c.overview},
		{"GET /api/buckets", viewers, c.listBuckets},
		{"GET /api/objects", viewers, c.listObjects},
		{"GET /api/object", viewers, c.getObject},
		{"GET /api/object/download", viewers, c.downloadObject},
		{"PUT /api/object", admins, c.putObject},
		{"DELETE /api/object", admins, c.deleteObject},
		{"POST /api/objects/delete", admins, c.deleteObjects},

		{"GET /api/uploads", viewers, c.listUploads},
		{"DELETE /api/uploads/{upload_id}", admins, c.abortUpload},

		{"GET /api/jobs", viewers, c.listJobs},
		{"POST /api/jobs/dead/{id}/retry", admins, c.retryJob},
		{"DELETE /api/jobs/dead/{id}", admins, c.discardJob},

		{"GET /api/backends", admins, c.listBackends},
		{"POST /api/backends", admins, c.createBackend},
		{"PATCH /api/backends/{name}", admins, c.updateBackend},
		{"DELETE /api/backends/{name}", admins, c.deleteBackend},
		{"POST /api/backends/{name}/drain", admins, c.startDrain},
		{"DELETE /api/backends/{name}/drain", admins, c.cancelDrain},

		{"GET /api/config", admins, c.showConfig},
	} {
		mux.HandleFunc(rt.pattern, c.authorize(rt.who, rt.fn))
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		c.fail(w, r, notFound("unknown API route"))
	})
	c.api = mux
}

// authorize is the single place that checks the session, the forced
// password change and the role before a handler runs.
func (c *Console) authorize(who access, fn handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p *principal
		if who != public {
			cookie, err := r.Cookie(CookieName)
			if err != nil || cookie.Value == "" {
				c.fail(w, r, errUnauthorized)
				return
			}
			got, err := c.sessions.verify(r.Context(), cookie.Value)
			if err != nil {
				if err == errUnauthorized {
					clearSessionCookie(w, r)
				}
				c.fail(w, r, err)
				return
			}
			p = &got
			if who != anyone && p.user.MustChangePassword {
				c.fail(w, r, errChangePassword)
				return
			}
			if who == admins && p.user.Role != store.RoleAdmin {
				c.fail(w, r, errForbidden)
				return
			}
		}
		if err := fn(w, r, p); err != nil {
			c.fail(w, r, err)
		}
	}
}

func (c *Console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	switch {
	case r.URL.Path == "/healthz":
		c.healthz(w, r)
	case r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/"):
		h.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(CSRFHeader) != "1" {
			c.fail(w, r, errCSRF)
			return
		}
		c.api.ServeHTTP(w, r)
	default:
		c.ui.ServeHTTP(w, r)
	}
}

func (c *Console) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := c.st.Ping(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("database unreachable\n"))
		return
	}
	w.Write([]byte("ok"))
}
