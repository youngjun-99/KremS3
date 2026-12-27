package console_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"golang.org/x/crypto/bcrypt"

	"github.com/youngjun-99/krems3/internal/app"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/console"
	"github.com/youngjun-99/krems3/internal/console/web"
	"github.com/youngjun-99/krems3/internal/store"
)

const adminPassword = "correct horse battery"

// harness runs krems3 (three in-memory S3 backends behind the gateway) and
// its console, each on an httptest server.
type harness struct {
	t       *testing.T
	o       opts
	app     *app.App
	console *console.Console
	url     string // console
	s3url   string // public S3 gateway
	s3      *s3.Client
	fakes   map[string]*s3mem.Backend
	flaky   map[string]*flaky
	clock   *clock
	dsn     string
	log     bytes.Buffer // what the console logged while starting
}

// firstPassword reads the first account's password where an operator would:
// in the log.
func (h *harness) firstPassword() string {
	h.t.Helper()
	_, rest, ok := strings.Cut(h.log.String(), " password=")
	if !ok {
		h.t.Fatalf("no password in the log: %s", h.log.String())
	}
	return strings.Fields(rest)[0]
}

type opts struct {
	hotQuota, coldQuota string
	hotPools            string
	extra               string // appended to the YAML
	freshAdmin          bool   // keep the first account the console makes instead of seeding admin/adminPassword
}

// flaky lets a test make a fake backend fail every request.
type flaky struct {
	h    http.Handler
	fail atomic.Bool
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.fail.Load() {
		http.Error(w, "backend down", http.StatusInternalServerError)
		return
	}
	f.h.ServeHTTP(w, r)
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

// forEachDB runs fn against SQLite, and against MySQL too when
// KREMS3_TEST_MYSQL_DSN is set.
func forEachDB(t *testing.T, o opts, fn func(t *testing.T, h *harness)) {
	t.Run("sqlite", func(t *testing.T) {
		fn(t, newHarness(t, o, "sqlite:"+filepath.Join(t.TempDir(), "krems3.db")))
	})
	if dsn := os.Getenv("KREMS3_TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) {
			fn(t, newHarness(t, o, dsn))
		})
	}
}

// wipeMySQL empties every table, so each test starts from nothing (the
// packages share one database).
func wipeMySQL(t *testing.T, dsn string) {
	t.Helper()
	st, err := store.Open(context.Background(), dsn) // creates the tables on a fresh database
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("mysql", strings.TrimPrefix(dsn, "mysql://"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tbl := range []string{"objects", "backend_state", "intents", "jobs", "jobs_dead", "usage_counters",
		"multipart_uploads", "multipart_parts", "console_users", "console_identities", "console_sessions", "backends", "object_heat", "drains"} {
		if _, err := db.Exec("DELETE FROM " + tbl); err != nil {
			t.Fatal(err)
		}
	}
}

func newHarness(t *testing.T, o opts, dsn string) *harness {
	t.Helper()
	if o.hotQuota == "" {
		o.hotQuota = "1GiB"
	}
	if o.coldQuota == "" {
		o.coldQuota = "1GiB"
	}
	if o.hotPools == "" {
		o.hotPools = "[]"
	}
	if strings.HasPrefix(dsn, "mysql://") {
		wipeMySQL(t, dsn)
		t.Cleanup(func() { wipeMySQL(t, dsn) }) // runs last: after the app has closed
	}
	h := &harness{t: t, o: o, fakes: map[string]*s3mem.Backend{}, flaky: map[string]*flaky{}, clock: &clock{}, dsn: dsn}
	endpoints := map[string]string{}
	for _, name := range []string{"r2", "oci-a", "oci-b"} {
		mem := s3mem.New()
		if err := mem.CreateBucket("store"); err != nil {
			t.Fatal(err)
		}
		f := &flaky{h: gofakes3.New(mem, gofakes3.WithTimeSkewLimit(0)).Server()}
		ts := httptest.NewServer(f)
		t.Cleanup(ts.Close)
		h.fakes[name], h.flaky[name], endpoints[name] = mem, f, ts.URL
	}
	yaml := fmt.Sprintf(`
database: {dsn: %q}
auth:
  keys: [{access_key: app, secret_key: app-secret}]
buckets: [images, docs]
backends:
  - {name: r2, tier: hot, endpoint: %q, region: auto, bucket: store, access_key_id: r2-key, secret_access_key: r2-secret,
     quota_bytes: %s, unmetered: [DeleteObject], request_pools: %s}
  - {name: oci-a, tier: cold, endpoint: %q, bucket: store, access_key_id: k, secret_access_key: oci-secret, quota_bytes: %s,
     request_pools: [{name: all, ops: ["*"], limit: 45000}]}
  - {name: oci-b, tier: cold, endpoint: %q, bucket: store, access_key_id: k, secret_access_key: oci-secret, quota_bytes: %s}
multipart: {reserve: 1MiB}
`, dsn, endpoints["r2"], o.hotQuota, o.hotPools, endpoints["oci-a"], o.coldQuota, endpoints["oci-b"], o.coldQuota) + o.extra
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("KREMS3_TEST_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	a, err := app.New(context.Background(), cfg, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	h.app = a
	gw := httptest.NewServer(a.Gateway)
	t.Cleanup(gw.Close)
	h.s3url = gw.URL
	h.s3 = s3.New(s3.Options{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("app", "app-secret", ""),
		BaseEndpoint: aws.String(gw.URL), UsePathStyle: true, RetryMaxAttempts: 1,
	})
	if !o.freshAdmin {
		// An admin past its first login, so tests start signed in without the forced password change.
		hash, err := bcrypt.GenerateFromPassword([]byte(adminPassword), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Store.CreateConsoleUser(context.Background(), &store.ConsoleUser{
			Username: "admin", DisplayName: "Administrator", Role: store.RoleAdmin, PasswordHash: string(hash),
		}); err != nil {
			t.Fatal(err)
		}
	}
	h.console = h.newConsole()
	srv := httptest.NewServer(h.console)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// newConsole builds a console on the harness's app, as a restart would.
func (h *harness) newConsole() *console.Console {
	h.t.Helper()
	ui := web.HandlerFS(fstest.MapFS{
		"index.html":         {Data: []byte("<!doctype html><title>krems3</title>")},
		"assets/app-1a2b.js": {Data: []byte("console.log(1)")},
	})
	h.log.Reset()
	c, err := console.New(context.Background(), console.Options{
		Config: h.app.Config, Store: h.app.Store, Budget: h.app.Budget, Gateway: h.app.Gateway,
		Version: "test", StartedAt: time.UnixMilli(1_700_000_000_000), Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: &h.log}, nil)), WakeJobs: h.app.Jobs.Wake,
		WakeDrain: h.app.Drainer.Wake, Tiering: h.app.Tiering.Status,
		BcryptCost: bcrypt.MinCost, Now: h.clock.Now, UI: ui,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *harness) runJobs() {
	h.t.Helper()
	if _, err := h.app.Jobs.RunOnce(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) backendKeys(name string) []string {
	h.t.Helper()
	res, err := h.fakes[name].ListBucket("store", nil, gofakes3.ListBucketPage{})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, c := range res.Contents {
		out = append(out, c.Key)
	}
	sort.Strings(out)
	return out
}

// client is one browser: its own cookie jar.
type client struct {
	h      *harness
	hc     *http.Client
	noCSRF bool
}

func (h *harness) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{h: h, hc: &http.Client{Jar: jar}}
}

type result struct {
	status int
	header http.Header
	body   []byte
}

func (r result) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decoding %s: %v", r.body, err)
	}
}

func (r result) code(t *testing.T) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	r.decode(t, &e)
	if e.Error == "" {
		t.Fatalf("error without a message: %s", r.body)
	}
	return e.Code
}

// send makes a request. body is sent as is when it is a string or []byte,
// and as JSON otherwise.
func (c *client) send(method, path string, body any, hdr ...string) result {
	c.h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			c.h.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.h.url+path, rd)
	if err != nil {
		c.h.t.Fatal(err)
	}
	if method != http.MethodGet && method != http.MethodHead && !c.noCSRF {
		req.Header.Set(console.CSRFHeader, "1")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return result{status: resp.StatusCode, header: resp.Header, body: raw}
}

// expect makes a request and fails the test unless it answers want.
func (c *client) expect(want int, method, path string, body any, hdr ...string) result {
	c.h.t.Helper()
	r := c.send(method, path, body, hdr...)
	if r.status != want {
		c.h.t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.status, want, r.body)
	}
	return r
}

// expectErr checks an error answer's status and code.
func (c *client) expectErr(want int, code, method, path string, body any, hdr ...string) {
	c.h.t.Helper()
	r := c.expect(want, method, path, body, hdr...)
	if got := r.code(c.h.t); got != code {
		c.h.t.Fatalf("%s %s: code %q, want %q: %s", method, path, got, code, r.body)
	}
}

type user struct {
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

func (h *harness) login(username, password string) (*client, user) {
	h.t.Helper()
	c := h.client()
	var u user
	c.expect(200, "POST", "/api/auth/login", map[string]string{"username": username, "password": password}).decode(h.t, &u)
	return c, u
}

func (h *harness) admin() *client {
	h.t.Helper()
	c, _ := h.login("admin", adminPassword)
	return c
}

// newUser creates an account as admin and logs it in with its password
// changed, ready to use.
func (h *harness) newUser(admin *client, username, role string) (*client, user) {
	h.t.Helper()
	admin.expect(201, "POST", "/api/users", map[string]string{"username": username, "display_name": username, "role": role, "password": "first-password"})
	c, u := h.login(username, "first-password")
	c.expect(204, "POST", "/api/users/me/password", map[string]string{"current_password": "first-password", "new_password": username + "-password"})
	u.MustChangePassword = false
	return c, u
}
