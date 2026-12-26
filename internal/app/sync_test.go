package app_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"github.com/youngjun-99/krems3/internal/pathfmt"
	"github.com/youngjun-99/krems3/internal/syncer"
)

func (h *harness) syncer(apply bool) *syncer.Syncer {
	return &syncer.Syncer{Store: h.app.Store, Budget: h.app.Budget, Backends: h.app.Backends, Apply: apply}
}

func (h *harness) rawBackendPut(backend, path, body string) {
	h.t.Helper()
	if _, err := h.fakes[backend].PutObject("store", path, map[string]string{"Content-Type": "text/plain"}, strings.NewReader(body), int64(len(body)), nil); err != nil {
		h.t.Fatal(err)
	}
}

func uuidAt(t time.Time) uuid.UUID {
	id := uuid.Must(uuid.NewV7())
	ms := uint64(t.UnixMilli())
	for i := 0; i < 6; i++ {
		id[i] = byte(ms >> (40 - 8*i))
	}
	return id
}

func byBackend(rs []*syncer.Report) map[string]*syncer.Report {
	m := map[string]*syncer.Report{}
	for _, r := range rs {
		m[r.Backend] = r
	}
	return m
}

func TestSyncFindsAndRepairs(t *testing.T) {
	h := newHarness(t, opts{hotQuota: "10B", coldQuota: "1MiB"})
	ctx := context.Background()
	h.put("hot.txt", "hot")                 // r2
	h.put("cold.txt", "cold data, too big") // oci (r2 is 10 bytes)
	h.put("gone.txt", "gone")               // r2; its bytes will vanish

	hot, _ := h.app.Store.Get(ctx, "images", "hot.txt")
	gone, _ := h.app.Store.Get(ctx, "images", "gone.txt")

	// An older stray copy of hot.txt, a newer one, a foreign file, and a
	// key the database never heard of.
	h.rawBackendPut("r2", pathfmt.Build("images", "hot.txt", uuidAt(time.Now().Add(-time.Hour))), "old")
	newer := pathfmt.Build("images", "hot.txt", uuidAt(time.Now().Add(time.Hour)))
	h.rawBackendPut("r2", newer, "newer")
	h.rawBackendPut("r2", "notes/readme.md", "not krems3's")
	h.rawBackendPut("oci-a", pathfmt.Build("docs", "lost.txt", uuidAt(time.Now())), "lost but found")
	h.fakes["r2"].DeleteObject("store", gone.Path)

	reports, err := h.syncer(false).Run(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	r := byBackend(reports)
	if r["r2"].OK != 1 || len(r["r2"].Orphans) != 1 || len(r["r2"].Conflicts) != 1 || r["r2"].Conflicts[0].Path != newer ||
		len(r["r2"].Foreign) != 1 || len(r["r2"].Missing) != 1 || r["r2"].Missing[0].Key != "gone.txt" {
		t.Fatalf("r2 report %+v", r["r2"])
	}
	coldName := "oci-a"
	if len(h.backendKeys("oci-b")) > 0 {
		coldName = "oci-b"
	}
	lostOn := r["oci-a"]
	if len(lostOn.Imported) != 1 || lostOn.Imported[0].Key != "lost.txt" {
		t.Fatalf("oci-a report %+v", lostOn)
	}
	if r[coldName].OK != 1 {
		t.Fatalf("%s report %+v", coldName, r[coldName])
	}
	// A dry run changes nothing.
	if _, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("lost.txt")}); err == nil {
		t.Fatal("dry run imported")
	}

	if _, err := h.syncer(true).Run(ctx, ""); err != nil {
		t.Fatal(err)
	}
	h.runJobs()
	g, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("lost.txt")})
	if err != nil || aws.ToString(g.ContentType) != "text/plain" {
		t.Fatalf("imported object: %v %v", g, err)
	}
	keys := h.backendKeys("r2")
	if len(keys) != 3 { // hot.txt, the newer conflict (kept), notes/readme.md
		t.Fatalf("r2 after apply %v", keys)
	}
	for _, k := range keys {
		if k != hot.Path && k != newer && k != "notes/readme.md" {
			t.Fatalf("unexpected copy left: %s", k)
		}
	}
}

func TestSyncRebuildsLostDatabase(t *testing.T) {
	h := newHarness(t, opts{})
	ctx := context.Background()
	h.put("a/1.txt", "one")
	h.put("a/1.txt", "one, again") // the first copy waits for deletion
	if _, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("b.jpg"), Body: strings.NewReader("jpg"),
		ContentType: aws.String("image/jpeg"), Metadata: map[string]string{"owner": "yj"}}); err != nil {
		t.Fatal(err)
	}
	want, _ := h.app.Store.Get(ctx, "images", "a/1.txt")

	// The database is gone; a fresh one is rebuilt from the buckets.
	fresh, url := h.open("sqlite:" + filepath.Join(t.TempDir(), "fresh.db"))
	h.app, h.url = fresh, url
	h.s3 = h.client("app", "app-secret")
	reports, err := h.syncer(true).Run(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	r := byBackend(reports)["r2"]
	if len(r.Imported) != 2 || len(r.Orphans) != 1 {
		t.Fatalf("rebuild report %+v", r)
	}
	got, err := h.app.Store.Get(ctx, "images", "a/1.txt")
	if err != nil || got.Path != want.Path {
		t.Fatalf("rebuilt a/1.txt -> %+v (want path %s) %v", got, want.Path, err)
	}
	if h.get("a/1.txt") != "one, again" {
		t.Fatal("rebuilt the older copy")
	}
	hd, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("b.jpg")})
	if err != nil || aws.ToString(hd.ContentType) != "image/jpeg" || hd.Metadata["owner"] != "yj" || aws.ToString(hd.ETag) != `"`+md5hex("jpg")+`"` {
		t.Fatalf("rebuilt metadata %+v %v", hd, err)
	}
	h.runJobs()
	if n := len(h.backendKeys("r2")); n != 2 {
		t.Fatalf("r2 holds %d copies after rebuild", n)
	}
	if got := h.used("r2"); got != int64(len("one, again")+len("jpg")) {
		t.Fatalf("used %d", got)
	}
}
