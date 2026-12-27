package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// testStores opens a fresh SQLite store, plus a MySQL one when
// KREMS3_TEST_MYSQL_DSN is set (mysql://user:pass@tcp(host:port)/db).
func testStores(t *testing.T) map[string]*Store {
	t.Helper()
	ctx := context.Background()
	out := map[string]*Store{}
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	out["sqlite"] = s
	if dsn := os.Getenv("KREMS3_TEST_MYSQL_DSN"); dsn != "" {
		m, err := Open(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		for _, tbl := range []string{"objects", "backend_state", "intents", "jobs", "jobs_dead", "usage_counters", "multipart_parts", "multipart_uploads", "backends", "object_heat", "drains"} {
			if _, err := m.db.Exec("DELETE FROM " + tbl); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { m.Close() })
		out["mysql"] = m
	}
	for _, st := range out {
		if err := st.EnsureBackends(ctx, []string{"r2", "oci-a"}); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func used(t *testing.T, s *Store, backend string) int64 {
	t.Helper()
	u, err := s.UsedBytes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return u[backend]
}

func put(t *testing.T, s *Store, id, backend, key string, size int64) *Object {
	t.Helper()
	ctx := context.Background()
	path := "images/" + id + "_" + key
	if err := s.Reserve(ctx, id, backend, 1000, size, path, "put"); err != nil {
		t.Fatal(err)
	}
	now := s.nowMs()
	obj := &Object{Bucket: "images", Key: key, Backend: backend, Path: path, Size: size, ETag: "e", ContentType: "image/jpeg",
		Meta: map[string]string{"Cache-Control": "max-age=60"}, CreatedAt: now, UpdatedAt: now}
	if _, err := s.Commit(ctx, id, obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestSpaceAndJobs(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			put(t, s, "id1", "r2", "cat.jpg", 600)
			if got := used(t, s, "r2"); got != 600 {
				t.Fatalf("used %d", got)
			}
			if err := s.Reserve(ctx, "id2", "r2", 1000, 500, "p", "put"); !errors.Is(err, ErrNoSpace) {
				t.Fatalf("over quota: %v", err)
			}
			if err := s.Reserve(ctx, "id3", "r2", 1000, 300, "p3", "put"); err != nil {
				t.Fatal(err)
			}
			if err := s.CancelIntent(ctx, "id3"); err != nil {
				t.Fatal(err)
			}
			if got := used(t, s, "r2"); got != 600 {
				t.Fatalf("after cancel used %d", got)
			}

			// Overwrite: old copy queued for deletion, still counted.
			put(t, s, "id4", "r2", "cat.jpg", 200)
			if got := used(t, s, "r2"); got != 800 {
				t.Fatalf("after overwrite used %d", got)
			}
			o, err := s.Get(ctx, "images", "cat.jpg")
			if err != nil || o.Path != "images/id4_cat.jpg" || o.Meta["Cache-Control"] != "max-age=60" {
				t.Fatalf("get %+v %v", o, err)
			}
			jobs, err := s.DueJobs(ctx, 10)
			if err != nil || len(jobs) != 1 || jobs[0].Path != "images/id1_cat.jpg" || jobs[0].Bytes != 600 {
				t.Fatalf("jobs %+v %v", jobs, err)
			}
			if err := s.JobRetry(ctx, jobs[0], "boom", s.nowMs()-1); err != nil {
				t.Fatal(err)
			}
			jobs, _ = s.DueJobs(ctx, 10)
			if jobs[0].Attempts != 1 || jobs[0].LastError != "boom" {
				t.Fatalf("retry not recorded: %+v", jobs[0])
			}
			if err := s.JobDone(ctx, jobs[0]); err != nil {
				t.Fatal(err)
			}
			if got := used(t, s, "r2"); got != 200 {
				t.Fatalf("after job used %d", got)
			}

			// A move that loses the race to a client write.
			if err := s.Reserve(ctx, "mv1", "oci-a", 1000, 200, "images/mv1_cat.jpg", "move"); err != nil {
				t.Fatal(err)
			}
			put(t, s, "id5", "r2", "cat.jpg", 100) // the client write
			if err := s.Relocate(ctx, "mv1", "images", "cat.jpg", o.Path, 0); !errors.Is(err, ErrChanged) {
				t.Fatalf("stale move: %v", err)
			}
			cur, _ := s.Get(ctx, "images", "cat.jpg")
			if cur.Path != "images/id5_cat.jpg" {
				t.Fatalf("move clobbered the client write: %s", cur.Path)
			}
			jobs, _ = s.DueJobs(ctx, 10)
			var paths []string
			for _, j := range jobs {
				paths = append(paths, j.Backend+":"+j.Path)
			}
			sort.Strings(paths)
			if fmt.Sprint(paths) != "[oci-a:images/mv1_cat.jpg r2:images/id4_cat.jpg]" {
				t.Fatalf("jobs %v", paths)
			}

			if d, err := s.Delete(ctx, "images", "cat.jpg"); err != nil || d == nil {
				t.Fatalf("delete %v %v", d, err)
			}
			if _, err := s.Get(ctx, "images", "cat.jpg"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("after delete: %v", err)
			}
			if d, err := s.Delete(ctx, "images", "cat.jpg"); err != nil || d != nil {
				t.Fatalf("second delete %v %v", d, err)
			}

			jobs, _ = s.DueJobs(ctx, 10)
			if err := s.JobDead(ctx, jobs[0], "gone"); err != nil {
				t.Fatal(err)
			}
			q, dead, _ := s.JobCounts(ctx)
			if q != 2 || dead != 1 {
				t.Fatalf("queued %d dead %d", q, dead)
			}
		})
	}
}

func TestListOrder(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			keys := []string{"b", "a/b", "a", "a0", "é", "a/c/d", "Z"}
			for i, k := range keys {
				put(t, s, fmt.Sprintf("id%d", i), "r2", k, 1)
			}
			list := func(o ListOptions) string {
				o.Bucket, o.Limit = "images", 100
				objs, err := s.List(ctx, o)
				if err != nil {
					t.Fatal(err)
				}
				var ks []string
				for _, ob := range objs {
					ks = append(ks, ob.Key)
				}
				return fmt.Sprint(ks)
			}
			if got := list(ListOptions{}); got != "[Z a a/b a/c/d a0 b é]" {
				t.Errorf("all = %s", got)
			}
			if got := list(ListOptions{Prefix: "a/"}); got != "[a/b a/c/d]" {
				t.Errorf("prefix = %s", got)
			}
			if got := list(ListOptions{Start: "a/b"}); got != "[a/c/d a0 b é]" {
				t.Errorf("start = %s", got)
			}
			if got := list(ListOptions{Start: "a/c/", Inclusive: true, Prefix: "a"}); got != "[a/c/d a0]" {
				t.Errorf("start+prefix = %s", got)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			k := UsageKey{"r2", "2026-11", "class_a"}
			for i := 0; i < 2; i++ {
				if err := s.AddUsage(ctx, map[UsageKey]int64{k: 5, {"r2", "2026-11", "egress_bytes"}: 1 << 40}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.LoadUsage(ctx, map[string]string{"r2": "2026-11", "oci-a": "2026-11"})
			if err != nil || got[k] != 10 || got[UsageKey{"r2", "2026-11", "egress_bytes"}] != 2<<40 {
				t.Fatalf("usage %v %v", got, err)
			}
		})
	}
}

func TestPrefixEnd(t *testing.T) {
	if e, ok := PrefixEnd("a/"); !ok || e != "a0" {
		t.Errorf("a/ -> %q", e)
	}
	if e, ok := PrefixEnd("a\xff"); !ok || e != "b" {
		t.Errorf("a\\xff -> %q", e)
	}
	if _, ok := PrefixEnd("\xff\xff"); ok {
		t.Error("all 0xff has no end")
	}
}

func TestStaleIntents(t *testing.T) {
	s := testStores(t)["sqlite"]
	ctx := context.Background()
	if err := s.Reserve(ctx, "old", "r2", 1000, 10, "p", "put"); err != nil {
		t.Fatal(err)
	}
	ins, err := s.StaleIntents(ctx, time.Now().Add(time.Hour).UnixMilli(), 10)
	if err != nil || len(ins) != 1 {
		t.Fatalf("%v %v", ins, err)
	}
	if err := s.AbandonIntent(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if got := used(t, s, "r2"); got != 10 {
		t.Fatalf("abandoned bytes must stay counted until deleted: %d", got)
	}
}

func TestUploadReservation(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			const quota = 1000
			start := func(id string, hint int64) *Upload {
				t.Helper()
				u := &Upload{ID: id, Bucket: "images", Key: id, Backend: "r2", Path: "images/" + id + "_k", BackendUploadID: "b-" + id,
					ContentType: "x", CreatedAt: s.nowMs(), HintBytes: hint}
				if hint > 0 {
					if err := s.Reserve(ctx, id, "r2", quota, hint, u.Path, IntentUpload); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.CreateUpload(ctx, u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			part := func(u *Upload, intent string, n int, size int64) {
				t.Helper()
				if err := s.ReservePart(ctx, intent, u, quota, size); err != nil {
					t.Fatalf("reserve part %s: %v", intent, err)
				}
				if err := s.PutPart(ctx, intent, u.ID, Part{Number: n, Size: size, ETag: "e", BackendETag: "b", UpdatedAt: s.nowMs()}); err != nil {
					t.Fatalf("put part %s: %v", intent, err)
				}
			}
			check := func(what string, u *Upload, wantUsed, wantReserved int64) {
				t.Helper()
				got, err := s.UploadByID(ctx, u.ID)
				if err != nil {
					t.Fatal(err)
				}
				if used := used(t, s, "r2"); used != wantUsed || got.ReservedBytes != wantReserved {
					t.Fatalf("%s: used %d reserved %d, want %d %d", what, used, got.ReservedBytes, wantUsed, wantReserved)
				}
			}

			// Before the upload is recorded its size is an intent like any
			// other; afterwards it lives on the upload, out of the sweep's reach.
			if err := s.Reserve(ctx, "u1", "r2", quota, 600, "images/u1_k", IntentUpload); err != nil {
				t.Fatal(err)
			}
			if ins, _ := s.StaleIntents(ctx, s.nowMs()+1, 10); len(ins) != 1 || ins[0].Kind != IntentUpload {
				t.Fatalf("stale intents before create: %+v", ins)
			}
			u := &Upload{ID: "u1", Bucket: "images", Key: "u1", Backend: "r2", Path: "images/u1_k", BackendUploadID: "b-u1", CreatedAt: s.nowMs(), HintBytes: 600}
			if err := s.CreateUpload(ctx, u); err != nil {
				t.Fatal(err)
			}
			if ins, _ := s.StaleIntents(ctx, s.nowMs()+1, 10); len(ins) != 0 {
				t.Fatalf("stale intents after create: %+v", ins)
			}
			check("created", u, 600, 600)
			ups, err := s.ListUploads(ctx, "images", "", "", "", 10)
			if err != nil || len(ups) != 1 || ups[0].HintBytes != 600 || ups[0].ReservedBytes != 600 {
				t.Fatalf("list uploads %+v %v", ups, err)
			}

			part(u, "p1", 1, 250)
			part(u, "p2", 2, 250)
			check("parts within the hint", u, 600, 100)
			// 100 from the reservation, 150 more from free space; the part it
			// replaces gives its 250 back to the reservation.
			part(u, "p2b", 2, 250)
			check("replaced part", u, 750, 250)
			// A part that never made it gives back what it took.
			if err := s.ReservePart(ctx, "p3", u, quota, 200); err != nil {
				t.Fatal(err)
			}
			check("part in flight", u, 750, 50)
			if err := s.CancelIntent(ctx, "p3"); err != nil {
				t.Fatal(err)
			}
			check("part cancelled", u, 750, 250)
			// Past the reservation, the rest has to fit in free space, or
			// nothing changes.
			if err := s.ReservePart(ctx, "p4", u, quota, 600); !errors.Is(err, ErrNoSpace) {
				t.Fatalf("overflow: %v", err)
			}
			check("overflow refused", u, 750, 250)
			if _, after, err := s.RecomputeUsed(ctx); err != nil || after["r2"] != 750 {
				t.Fatalf("recompute %v %v", after, err)
			}

			// A part still in flight when the upload completes is released
			// whole once it lands: the reservation it came from is gone.
			if err := s.ReservePart(ctx, "late", u, quota, 100); err != nil {
				t.Fatal(err)
			}
			obj := &Object{Bucket: "images", Key: "u1", Backend: "r2", Path: u.Path, Size: 500, ETag: "e-2"}
			if _, err := s.CompleteUpload(ctx, u.ID, []int{1, 2}, obj); err != nil {
				t.Fatal(err)
			}
			if got := used(t, s, "r2"); got != 600 {
				t.Fatalf("after complete used %d, want the object and the part in flight", got)
			}
			if err := s.PutPart(ctx, "late", u.ID, Part{Number: 3, Size: 100}); !errors.Is(err, ErrNoSuchUpload) {
				t.Fatalf("late part: %v", err)
			}
			if got := used(t, s, "r2"); got != 500 {
				t.Fatalf("after late part used %d", got)
			}

			// Abort releases what is left of the reservation at once, the
			// parts once the backend has discarded them.
			v := start("u2", 300)
			part(v, "q1", 1, 100)
			check("second upload", v, 800, 200)
			if err := s.AbortUpload(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			check("aborting", v, 600, 0)
			jobs, _ := s.DueJobs(ctx, 10)
			for _, j := range jobs {
				if j.Kind == JobAbortUpload {
					if err := s.FinishAbort(ctx, j); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := used(t, s, "r2"); got != 500 {
				t.Fatalf("after abort used %d", got)
			}

			// Without a hint nothing changes: a replaced part is released.
			w := start("u3", 0)
			part(w, "r1", 1, 50)
			part(w, "r1b", 1, 30)
			check("no hint", w, 530, 0)
		})
	}
}

func TestMigrateAgain(t *testing.T) {
	ctx := context.Background()
	dsns := map[string]string{"sqlite": "sqlite:" + filepath.Join(t.TempDir(), "m.db")}
	if dsn := os.Getenv("KREMS3_TEST_MYSQL_DSN"); dsn != "" {
		dsns["mysql"] = dsn
	}
	for name, dsn := range dsns {
		t.Run(name, func(t *testing.T) {
			s, err := Open(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			// As if no migration had been recorded (each one died before its
			// row was written): every statement must run again cleanly.
			_, err = s.db.Exec(`DELETE FROM schema_migrations`)
			s.Close()
			if err != nil {
				t.Fatal(err)
			}
			s, err = Open(ctx, dsn)
			if err != nil {
				t.Fatalf("rerun: %v", err)
			}
			defer s.Close()
			var v int
			if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != len(migrations) {
				t.Fatalf("version %d %v", v, err)
			}
		})
	}
}

// Sessions from before migration 8 do not say whether single sign-on opened
// them, so those of accounts with an identity end.
func TestMigrationEndsSessionsThatMayBeSSO(t *testing.T) {
	ctx := context.Background()
	dsn := "sqlite:" + filepath.Join(t.TempDir(), "m.db")
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE console_sessions DROP COLUMN sso`,
		`DELETE FROM schema_migrations WHERE version >= 8`,
		`INSERT INTO console_identities (issuer, subject, user_id, created_at) VALUES ('i', 's', 1, 1)`,
		`INSERT INTO console_sessions (id, user_id, created_at, last_seen_at, user_agent, ip) VALUES ('linked', 1, 1, 1, '', ''), ('password', 2, 1, 1, '', '')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.GetConsoleSession(ctx, "linked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session of a linked account: %v", err)
	}
	if cs, err := s.GetConsoleSession(ctx, "password"); err != nil || cs.SSO != "" {
		t.Fatalf("session of a password account: %+v %v", cs, err)
	}
}

func TestSQLitePathWithURICharacters(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "a#b?c%d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "krems3#1.db")
	s, err := Open(ctx, "sqlite:"+path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the database is not at the path given: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("opened the file named by the part of the path before #")
	}
}
