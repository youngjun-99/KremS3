package app_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/sigv4"
	"github.com/youngjun-99/krems3/internal/store"
	"github.com/youngjun-99/krems3/internal/tier"
)

const day = 24 * time.Hour

func (h *harness) object(key string) *store.Object {
	h.t.Helper()
	o, err := h.app.Store.Get(context.Background(), "images", key)
	if err != nil {
		h.t.Fatalf("%s: %v", key, err)
	}
	return o
}

// at moves the clocks tiering and the job queue go by.
func (h *harness) at(d time.Duration) {
	now := func() time.Time { return time.Now().Add(d) }
	h.app.Tiering.Now, h.app.Store.Now, h.app.Heat.Now = now, now, now
}

func (h *harness) tierOnce() tier.Status {
	h.t.Helper()
	if err := h.app.Heat.Flush(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	st, err := h.app.Tiering.RunOnce(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) drainOnce() store.Drain {
	h.t.Helper()
	if err := h.app.Drainer.RunOnce(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	d, err := h.app.Store.Drains(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return d["r2"]
}

// checkUsed fails if used_bytes has drifted from what the database accounts for.
func (h *harness) checkUsed() {
	h.t.Helper()
	before, after, err := h.app.Store.RecomputeUsed(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for b := range before {
		if before[b] != after[b] {
			h.t.Fatalf("used_bytes drifted: %v, accounted %v", before, after)
		}
	}
}

func TestTieringMovesByReads(t *testing.T) {
	for _, h := range harnesses(t, opts{extra: "tiering: {promote: {min_reads: 6}}\n"}) {
		ctx := context.Background()
		h.at(0)
		if _, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("a/cold.jpg"), Body: strings.NewReader("cold bytes"),
			ContentType: aws.String("image/jpeg"), Metadata: map[string]string{"owner": "yj"}}); err != nil {
			t.Fatal(err)
		}
		h.put("read.jpg", "read bytes")
		h.put("empty", "")
		if st := h.tierOnce(); st.Demoted+st.Promoted != 0 {
			t.Fatalf("new objects moved: %+v", st)
		}

		h.at(8 * day)
		for range 5 {
			h.get("read.jpg")
		}
		was := h.object("a/cold.jpg")
		if st := h.tierOnce(); st.Demoted != 1 || st.Promoted != 0 {
			t.Fatalf("after 8 days: %+v", st)
		}
		now := h.object("a/cold.jpg")
		if now.Backend == "r2" || now.Path == was.Path || now.UpdatedAt != was.UpdatedAt || now.ETag != was.ETag || now.Meta["x-amz-meta-owner"] != "yj" {
			t.Fatalf("demoted to %+v, was %+v", now, was)
		}
		if h.object("read.jpg").Backend != "r2" || h.object("empty").Backend != "r2" {
			t.Fatal("a read or an empty object was demoted")
		}
		if h.object("read.jpg").LastReadAt == 0 {
			t.Fatal("last_read_at was not kept")
		}
		if h.get("a/cold.jpg") != "cold bytes" { // read 1 of 6
			t.Fatal("wrong bytes after the move")
		}

		// The old copy stays for readers already sent to it, then goes.
		h.runJobs()
		if n := len(h.backendKeys("r2")); n != 3 {
			t.Fatalf("r2 holds %d copies right after the move", n)
		}
		h.at(8*day + 11*time.Minute)
		h.runJobs()
		if n := len(h.backendKeys("r2")); n != 2 {
			t.Fatalf("r2 holds %d copies after the wait", n)
		}
		h.checkUsed()

		if st := h.tierOnce(); st.Promoted != 0 {
			t.Fatalf("promoted after one read: %+v", st)
		}
		for range 5 {
			h.get("a/cold.jpg")
		}
		if st := h.tierOnce(); st.Promoted != 1 || h.object("a/cold.jpg").Backend != "r2" {
			t.Fatalf("not promoted: %+v", st)
		}
		if st := h.tierOnce(); st.Demoted+st.Promoted != 0 {
			t.Fatalf("moved back and forth: %+v", st)
		}
		h.checkUsed()

		// Deleting an object forgets its reads.
		if _, err := h.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("images"), Key: aws.String("a/cold.jpg")}); err != nil {
			t.Fatal(err)
		}
		if hot, err := h.app.Store.HotObjects(ctx, "r2", 0, 1, 10); err != nil || len(hot) != 1 || hot[0].Key != "read.jpg" {
			t.Fatalf("hot objects %v %v", hot, err)
		}
	}
}

func TestTieringWatermark(t *testing.T) {
	h := newHarness(t, opts{hotQuota: "100B", extra: "tiering: {promote: {min_reads: 5}}\n"})
	h.at(0)
	for _, k := range []string{"a", "b", "c", "d"} {
		h.put(k, strings.Repeat(k, 22))
	}
	for range 5 {
		h.get("a") // popular enough to be promoted: must stay
	}
	h.get("b")
	// 88 of 100 bytes: over 80, so the coldest go until 60 or less are left.
	if st := h.tierOnce(); st.Demoted != 2 {
		t.Fatalf("%+v", st)
	}
	for k, hot := range map[string]bool{"a": true, "b": true, "c": false, "d": false} {
		if got := h.object(k).Backend == "r2"; got != hot {
			t.Errorf("%s on r2: %v, want %v", k, got, hot)
		}
	}
	// The copies waiting to be deleted do not count as still there.
	if st := h.tierOnce(); st.Demoted != 0 {
		t.Fatalf("demoted more than needed: %+v", st)
	}
}

func TestTieringLeavesRequestsForClients(t *testing.T) {
	h := newHarness(t, opts{hotPools: `[{name: class_b, ops: [GetObject], limit: 10}]`})
	h.at(8 * day)
	for _, k := range strings.Split("abcdefghijkl", "") {
		h.put(k, k)
	}
	h.at(16 * day)
	h.tierOnce()
	if u := h.app.Budget.Snapshot()["r2"]["class_b"]; u.Used != 8 {
		t.Fatalf("moves used %d of %d requests, want to stop at the 20%% reserve", u.Used, u.Limit)
	}
}

func TestMoveLosesToAClientWrite(t *testing.T) {
	h := newHarness(t, opts{})
	h.put("k", "old")
	stale := h.object("k")
	h.put("k", "newer")
	mv := &tier.Mover{Store: h.app.Store, Budget: h.app.Budget, Fleet: h.app.Fleet, Log: h.app.Log, WakeJobs: func() {}}
	moved, err := mv.Move(context.Background(), stale, h.app.Fleet.Get("oci-a"), 1<<30)
	if err != nil || moved {
		t.Fatalf("moved %v %v", moved, err)
	}
	h.runJobs()
	if h.get("k") != "newer" || len(h.backendKeys("oci-a")) != 0 {
		t.Fatal("the client's write did not win")
	}
	h.checkUsed()
}

func TestMoveInParts(t *testing.T) {
	h := newHarness(t, opts{})
	body := strings.Repeat("0123456789abcdef", 1<<16) + "tail" // 1 MiB + 4
	h.put("big", body)
	mv := &tier.Mover{Store: h.app.Store, Budget: h.app.Budget, Fleet: h.app.Fleet, Log: h.app.Log, WakeJobs: func() {}, SinglePut: 1 << 20, PartSize: 400 << 10}
	moved, err := mv.Move(context.Background(), h.object("big"), h.app.Fleet.Get("oci-a"), 1<<30)
	if err != nil || !moved {
		t.Fatalf("moved %v %v", moved, err)
	}
	if h.object("big").Backend != "oci-a" || h.get("big") != body {
		t.Fatal("wrong bytes after a multipart move")
	}
	h.checkUsed()
}

func TestMoveRefusesDamagedBytes(t *testing.T) {
	h := newHarness(t, opts{})
	h.put("k", "good")
	h.rawBackendPut("r2", h.object("k").Path, "evil")
	mv := &tier.Mover{Store: h.app.Store, Budget: h.app.Budget, Fleet: h.app.Fleet, Log: h.app.Log, WakeJobs: func() {}}
	if moved, err := mv.Move(context.Background(), h.object("k"), h.app.Fleet.Get("oci-a"), 1<<30); err == nil || moved {
		t.Fatalf("moved %v %v", moved, err)
	}
	h.runJobs()
	if h.object("k").Backend != "r2" || len(h.backendKeys("oci-a")) != 0 {
		t.Fatal("a damaged copy was kept")
	}
	h.checkUsed()
}

func TestDrain(t *testing.T) {
	for _, h := range harnesses(t, opts{extra: "multipart: {reserve: 1MiB}\n"}) {
		ctx := context.Background()
		h.at(0)
		h.put("a", "aaa")
		h.put("b/c", "bbbb")
		h.put("empty", "")
		up, err := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String("mp")})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.app.Fleet.StartDrain(ctx, "r2"); err != nil {
			t.Fatal(err)
		}
		h.put("new", "goes elsewhere")
		if b := h.object("new").Backend; b == "r2" {
			t.Fatal("a draining backend took a new object")
		}
		// A copy of an object on it goes elsewhere too.
		if _, err := h.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("images"), Key: aws.String("a2"), CopySource: aws.String("images/a")}); err != nil {
			t.Fatal(err)
		}
		if h.object("a2").Backend == "r2" {
			t.Fatal("a draining backend took a copy")
		}

		d := h.drainOnce()
		if d.State != store.DrainActive || d.MovedObjects != 3 || d.MovedBytes != 7 || d.LastError != "" {
			t.Fatalf("after one pass %+v", d)
		}
		if h.get("a") != "aaa" || h.get("b/c") != "bbbb" || h.get("empty") != "" {
			t.Fatal("wrong bytes after draining")
		}

		// An upload already under way finishes where it started and follows.
		part, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("images"), Key: aws.String("mp"), UploadId: up.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("part")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String("mp"), UploadId: up.UploadId, MultipartUpload: completed(part.ETag)}); err != nil {
			t.Fatal(err)
		}
		if d = h.drainOnce(); d.State != store.DrainActive || d.MovedObjects != 4 {
			t.Fatalf("after the upload %+v", d)
		}
		h.at(11 * time.Minute)
		h.runJobs()
		if d = h.drainOnce(); d.State != store.DrainDone || len(h.backendKeys("r2")) != 0 {
			t.Fatalf("not drained: %+v, r2 holds %v", d, h.backendKeys("r2"))
		}
		h.checkUsed()

		// Another process (`krems3 drain -cancel`) lets it take objects again.
		if err := h.app.Store.CancelDrain(ctx, "r2"); err != nil {
			t.Fatal(err)
		}
		h.drainOnce()
		h.put("back", "x")
		if h.object("back").Backend != "r2" {
			t.Fatal("still draining after a cancel")
		}
	}
}

func TestDrainSaysWhyItStopped(t *testing.T) {
	h := newHarness(t, opts{coldQuota: "10B", hotPools: `[{name: class_b, ops: [GetObject], limit: 2}]`})
	ctx := context.Background()
	h.put("big", strings.Repeat("x", 50))
	h.put("small", "123")
	h.put("small2", "123")
	h.put("small3", "123")
	if err := h.app.Fleet.StartDrain(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	if d := h.drainOnce(); d.LastError != tier.BlockedNoRequests || d.MovedObjects != 2 {
		t.Fatalf("%+v", d)
	}

	h = newHarness(t, opts{coldQuota: "10B"})
	h.put("big", strings.Repeat("x", 50))
	h.put("small", "123")
	if err := h.app.Fleet.StartDrain(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	if d := h.drainOnce(); d.LastError != tier.BlockedNoSpace || d.MovedObjects != 1 || h.object("big").Backend != "r2" {
		t.Fatalf("%+v", d)
	}
	for _, b := range []string{"oci-a", "oci-b"} {
		err := h.app.Fleet.StartDrain(ctx, b)
		if b == "oci-b" && err != fleet.ErrNowhereToGo {
			t.Fatalf("drained the last backend: %v", err)
		}
	}
}

// noFollow keeps redirects for the test to look at.
var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *harness) read(method, path string, hdr ...string) *http.Response {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.url+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (h *harness) setRedirect(rd config.Redirect) {
	h.t.Helper()
	h.app.Fleet.Get("r2").Config.Redirect = rd
}

func TestReadRedirects(t *testing.T) {
	h := newHarness(t, opts{extra: "redirect: {public_buckets: [images]}\n"})
	h.put("a b/고양이.jpg", "meow")
	path := "/-/r/images/" + url.PathEscape("a b") + "/" + url.PathEscape("고양이.jpg")

	// Without a redirect mode krems3 streams it.
	resp := h.read("GET", path)
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(b) != "meow" {
		t.Fatalf("streamed: %d %q", resp.StatusCode, b)
	}

	h.setRedirect(config.Redirect{Mode: config.RedirectPresign, TTL: config.Duration(time.Hour)})
	base := time.Now().Truncate(time.Hour)
	h.app.Gateway.Now = func() time.Time { return base.Add(time.Minute) }
	before := h.app.Budget.Snapshot()["r2"]["requests_total"].Used
	resp = h.read("GET", path)
	loc := resp.Header.Get("Location")
	if resp.StatusCode != 302 || !strings.HasPrefix(loc, h.endpoints["r2"]+"/store/images/") || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("presign: %d %q", resp.StatusCode, loc)
	}
	if used := h.app.Budget.Snapshot()["r2"]["requests_total"].Used; used != before+1 {
		t.Fatalf("the reader's request was not counted: %d -> %d", before, used)
	}
	if got, err := http.Get(loc); err != nil || got.StatusCode != 200 {
		t.Fatalf("following %s: %v %v", loc, got, err)
	} else if b, _ := io.ReadAll(got.Body); string(b) != "meow" {
		t.Fatalf("followed: %q", b)
	}
	h.app.Gateway.Now = func() time.Time { return base.Add(59 * time.Minute) }
	if again := h.read("GET", path).Header.Get("Location"); again != loc {
		t.Fatalf("the URL changed within one TTL:\n%s\n%s", loc, again)
	}
	h.app.Gateway.Now = func() time.Time { return base.Add(61 * time.Minute) }
	if next := h.read("GET", path).Header.Get("Location"); next == loc {
		t.Fatal("the URL outlived its TTL")
	}
	h.app.Gateway.Now = time.Now

	h.setRedirect(config.Redirect{Mode: config.RedirectPublic, URL: "https://img.example.com/"})
	resp = h.read("GET", path)
	if want := "https://img.example.com/" + sigv4.URIEncode(h.object("a b/고양이.jpg").Path, false); resp.Header.Get("Location") != want {
		t.Fatalf("public: %q, want %q", resp.Header.Get("Location"), want)
	}

	// Answers that need no bytes come from the database.
	if resp = h.read("HEAD", path); resp.StatusCode != 200 || resp.ContentLength != 4 {
		t.Fatalf("head: %d %d", resp.StatusCode, resp.ContentLength)
	}
	if resp = h.read("GET", path, "If-None-Match", `"`+md5hex("meow")+`"`); resp.StatusCode != 304 {
		t.Fatalf("if-none-match: %d", resp.StatusCode)
	}
	if resp = h.read("GET", "/-/r/images/nope"); resp.StatusCode != 404 {
		t.Fatalf("missing: %d", resp.StatusCode)
	}
	if resp = h.read("PUT", path); resp.StatusCode != 405 {
		t.Fatalf("put: %d", resp.StatusCode)
	}

	// A copy that lost its Content-Encoding on the backend is not linked to.
	if _, err := h.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("z"), Body: strings.NewReader("zz"), ContentEncoding: aws.String("br")}); err != nil {
		t.Fatal(err)
	}
	if resp = h.read("GET", "/-/r/images/z"); resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "br" {
		t.Fatalf("encoded: %d %v", resp.StatusCode, resp.Header)
	}

	// Redirects are reads too.
	if err := h.app.Heat.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hot, err := h.app.Store.HotObjects(context.Background(), "r2", 0, 5, 10); err != nil || len(hot) != 1 {
		t.Fatalf("reads not counted: %v %v", hot, err)
	}
}

func TestReadNeedsASignature(t *testing.T) {
	h := newHarness(t, opts{extra: "redirect: {public_buckets: [docs]}\n"})
	h.put("k", "v")
	h.setRedirect(config.Redirect{Mode: config.RedirectPresign, TTL: config.Duration(time.Hour)})
	for _, p := range []string{"/-/r/images/k", "/-/r/images/none", "/-/r/unknown/k", "/-/r/"} {
		if resp := h.read("GET", p); resp.StatusCode != 403 {
			t.Errorf("anonymous %s: %d", p, resp.StatusCode)
		}
	}
	u, _ := url.Parse(h.url + "/-/r/images/k")
	s := &sigv4.Signer{Credentials: sigv4.Credentials{AccessKey: "app", SecretKey: "app-secret"}, Region: "us-east-1"}
	resp, err := noFollow.Get(s.Presign("GET", u, time.Now(), time.Minute))
	if err != nil || resp.StatusCode != 302 {
		t.Fatalf("presigned: %v %v", resp, err)
	}
	if resp := h.read("GET", "/-/r/docs/none"); resp.StatusCode != 404 {
		t.Errorf("public bucket: %d", resp.StatusCode)
	}
}

func completed(etag *string) *types.CompletedMultipartUpload {
	return &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: etag}}}
}
