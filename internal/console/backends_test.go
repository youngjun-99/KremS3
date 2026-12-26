package console_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/youngjun-99/krems3/internal/app"
	"github.com/youngjun-99/krems3/internal/secretbox"
	"github.com/youngjun-99/krems3/internal/store"
)

type backendJSON struct {
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	Source          string `json:"source"`
	Tier            string `json:"tier"`
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	QuotaBytes      int64  `json:"quota_bytes"`
	RequestPools    []struct {
		Name  string   `json:"name"`
		Ops   []string `json:"ops"`
		Limit int64    `json:"limit"`
	} `json:"request_pools"`
}

// fakeBucket serves one more in-memory S3 with a bucket called name.
func fakeBucket(t *testing.T, name string) string {
	t.Helper()
	mem := s3mem.New()
	if err := mem.CreateBucket(name); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(gofakes3.New(mem, gofakes3.WithTimeSkewLimit(0)).Server())
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestBackendsFromTheConsole(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "krems3.key")
	// r2 is too small for the test object, so it lands on the next hot backend
	o := opts{hotQuota: "10", extra: fmt.Sprintf("secrets: {key_file: %q}\n", keyFile)}
	forEachDB(t, o, func(t *testing.T, h *harness) {
		os.Remove(keyFile)
		admin := h.admin()
		viewer, _ := h.newUser(admin, "eve", "viewer")
		viewer.expectErr(403, "forbidden", "GET", "/api/backends", nil)

		var list []backendJSON
		admin.expect(200, "GET", "/api/backends", nil).decode(t, &list)
		if len(list) != 3 || list[0].Name != "r2" || list[0].Source != "file" || list[1].Tier != "cold" {
			t.Fatalf("file backends %+v", list)
		}
		raw := admin.expect(200, "GET", "/api/backends", nil)
		if strings.Contains(string(raw.body), "secret") {
			t.Fatalf("a secret leaked: %s", raw.body)
		}
		if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
			t.Fatal("a key file appeared before any console backend")
		}

		url := fakeBucket(t, "extra")
		extra := map[string]any{
			"name": "extra", "provider": "s3", "tier": "cold", "endpoint": url, "region": "auto", "bucket": "extra",
			"access_key_id": "k", "secret_access_key": "s3cret", "quota_bytes": 1 << 20,
			"unmetered": []string{}, "request_pools": []map[string]any{{"name": "all", "ops": []string{"*"}, "limit": 100}},
			"period": map[string]any{"reset_day": 1, "timezone": "UTC"},
		}
		with := func(k string, v any) map[string]any {
			m := map[string]any{}
			for kk, vv := range extra {
				m[kk] = vv
			}
			m[k] = v
			return m
		}
		admin.expectErr(400, "backend_check_failed", "POST", "/api/backends", with("bucket", "missing"))
		admin.expectErr(400, "invalid", "POST", "/api/backends", with("name", "Bad Name"))
		admin.expectErr(400, "invalid", "POST", "/api/backends", with("secret_access_key", ""))
		admin.expectErr(400, "invalid", "POST", "/api/backends", with("endpoint", "not a url"))
		admin.expectErr(409, "conflict", "POST", "/api/backends", with("name", "r2"))

		var created backendJSON
		admin.expect(201, "POST", "/api/backends", extra).decode(t, &created)
		if created.Name != "extra" || created.Source != "console" || created.SecretAccessKey != "" || created.QuotaBytes != 1<<20 {
			t.Fatalf("created %+v", created)
		}
		admin.expectErr(409, "conflict", "POST", "/api/backends", extra)
		if _, err := os.Stat(keyFile); err != nil {
			t.Fatalf("no key file: %v", err)
		}
		rec, err := h.app.Store.GetBackendRecord(context.Background(), "extra")
		if err != nil || !strings.HasPrefix(rec.Secret, "v1:") || strings.Contains(rec.Secret+rec.Settings, "s3cret") {
			t.Fatalf("stored record %+v %v", rec, err)
		}

		// the file's backends are read-only here
		admin.expectErr(409, "file_managed", "PATCH", "/api/backends/r2", with("name", "r2"))
		admin.expectErr(409, "file_managed", "DELETE", "/api/backends/r2", nil)
		admin.expectErr(404, "not_found", "DELETE", "/api/backends/nope", nil)
		admin.expectErr(400, "invalid", "PATCH", "/api/backends/extra", with("name", "renamed"))

		// make it hot, keeping its secret
		var updated backendJSON
		admin.expect(200, "PATCH", "/api/backends/extra", with("secret_access_key", "")).decode(t, &updated)
		admin.expect(200, "PATCH", "/api/backends/extra", func() map[string]any {
			m := with("tier", "hot")
			delete(m, "secret_access_key")
			return m
		}()).decode(t, &updated)
		if fb := h.app.Fleet.Get("extra"); updated.Tier != "hot" || fb == nil || fb.Config.SecretAccessKey != "s3cret" {
			t.Fatalf("updated %+v %+v", updated, fb)
		}

		// an object lands on it, which keeps it from being removed
		admin.expect(201, "PUT", objPath("/api/object", "images", "big"), strings.Repeat("x", 100))
		obj, err := h.app.Store.Get(context.Background(), "images", "big")
		if err != nil || obj.Backend != "extra" {
			t.Fatalf("placed on %+v %v", obj, err)
		}
		var ov overview
		admin.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if len(ov.Backends) != 4 || ov.Backends[3].Name != "extra" || ov.Backends[3].Tier != "hot" || ov.Backends[3].ObjectCount != 1 {
			t.Fatalf("overview %+v", ov.Backends)
		}
		admin.expectErr(409, "backend_in_use", "DELETE", "/api/backends/extra", nil)
		admin.expect(204, "DELETE", objPath("/api/object", "images", "big"), nil)
		admin.expectErr(409, "backend_in_use", "DELETE", "/api/backends/extra", nil) // its delete job is queued
		h.runJobs()

		// a restart finds it again, with the key; another key cannot open it
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		again, err := app.New(context.Background(), h.app.Config, log, nil)
		if err != nil {
			t.Fatal(err)
		}
		if fb := again.Fleet.Get("extra"); fb == nil || fb.Config.SecretAccessKey != "s3cret" || fb.Source != "console" {
			t.Fatalf("after restart %+v", fb)
		}
		again.Close()
		t.Setenv(secretbox.EnvKey, base64.StdEncoding.EncodeToString(make([]byte, 32)))
		if a, err := app.New(context.Background(), h.app.Config, log, nil); err == nil {
			a.Close()
			t.Fatal("opened the secrets with another key")
		}
		t.Setenv(secretbox.EnvKey, "")

		admin.expect(204, "DELETE", "/api/backends/extra", nil)
		if h.app.Fleet.Get("extra") != nil {
			t.Fatal("still in the fleet")
		}
		if _, err := h.app.Store.GetBackendRecord(context.Background(), "extra"); err != store.ErrNotFound {
			t.Fatalf("record left: %v", err)
		}
		admin.expect(200, "GET", "/api/backends", nil).decode(t, &list)
		if len(list) != 3 {
			t.Fatalf("after delete %+v", list)
		}
	})
}

func TestDrainFromTheConsole(t *testing.T) {
	forEachDB(t, opts{extra: "tiering: {enabled: true}\n"}, func(t *testing.T, h *harness) {
		ctx := context.Background()
		admin := h.admin()
		viewer, _ := h.newUser(admin, "eve", "viewer")
		viewer.expectErr(403, "forbidden", "POST", "/api/backends/r2/drain", nil)
		admin.expectErr(404, "not_found", "POST", "/api/backends/nope/drain", nil)

		admin.expect(201, "PUT", objPath("/api/object", "images", "a"), "abc")
		var ov overview
		admin.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if ov.Backends[0].Drain != nil || !ov.Tiering.Enabled || ov.Tiering.RanAt != 0 {
			t.Fatalf("before %+v", ov)
		}

		// Backends in krems3.yaml can be drained too: only then can they be
		// taken out of the file.
		admin.expect(204, "POST", "/api/backends/r2/drain", nil)
		admin.expect(204, "POST", "/api/backends/oci-a/drain", nil)
		admin.expectErr(409, "nowhere_to_drain", "POST", "/api/backends/oci-b/drain", nil)
		admin.expect(204, "DELETE", "/api/backends/oci-a/drain", nil)
		if err := h.app.Drainer.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.app.Tiering.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		viewer.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if d := ov.Backends[0].Drain; d == nil || d.State != "draining" || d.MovedObjects != 1 || d.Objects != 0 || d.Jobs != 1 {
			t.Fatalf("draining %+v", d)
		}
		if ov.Backends[1].Drain != nil || ov.Tiering.RanAt == 0 {
			t.Fatalf("after %+v", ov)
		}
	})
}

func TestRedirectSettings(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "krems3.key")
	forEachDB(t, opts{extra: fmt.Sprintf("secrets: {key_file: %q}\n", keyFile)}, func(t *testing.T, h *harness) {
		admin := h.admin()
		body := func(redirect map[string]any) map[string]any {
			return map[string]any{
				"name": "extra", "provider": "s3", "tier": "hot", "endpoint": fakeBucket(t, "extra"), "region": "auto", "bucket": "extra",
				"access_key_id": "k", "secret_access_key": "s", "quota_bytes": 1 << 20, "redirect": redirect,
			}
		}
		admin.expectErr(400, "invalid", "POST", "/api/backends", body(map[string]any{"mode": "elsewhere"}))
		admin.expectErr(400, "invalid", "POST", "/api/backends", body(map[string]any{"mode": "public", "url": "img.example.com"}))
		admin.expectErr(400, "invalid", "POST", "/api/backends", body(map[string]any{"mode": "presign", "ttl_minutes": 60 * 24 * 7}))

		var got struct {
			Redirect struct {
				Mode       string `json:"mode"`
				TTLMinutes int64  `json:"ttl_minutes"`
				URL        string `json:"url"`
			} `json:"redirect"`
		}
		admin.expect(201, "POST", "/api/backends", body(map[string]any{"mode": "presign"})).decode(t, &got)
		if got.Redirect.Mode != "presign" || got.Redirect.TTLMinutes != 60 {
			t.Fatalf("created %+v", got)
		}
		admin.expect(200, "PATCH", "/api/backends/extra", body(map[string]any{"mode": "public", "url": "https://img.example.com"})).decode(t, &got)
		if got.Redirect.Mode != "public" || got.Redirect.URL != "https://img.example.com" {
			t.Fatalf("updated %+v", got)
		}
	})
}
