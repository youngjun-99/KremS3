package app_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	_ "github.com/go-sql-driver/mysql"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/youngjun-99/krems3/internal/app"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/pathfmt"
	"github.com/youngjun-99/krems3/internal/sigv4"
)

type harness struct {
	t         *testing.T
	app       *app.App
	url       string
	s3        *s3.Client
	fakes     map[string]*s3mem.Backend
	o         opts
	endpoints map[string]string
}

type opts struct {
	hotQuota  string
	hotPools  string
	dsn       string
	coldQuota string
	extra     string // appended to the YAML
}

func newHarness(t *testing.T, o opts) *harness {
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
	if o.dsn == "" {
		o.dsn = "sqlite:" + filepath.Join(t.TempDir(), "krems3.db")
	}
	h := &harness{t: t, fakes: map[string]*s3mem.Backend{}, o: o, endpoints: map[string]string{}}
	for _, name := range []string{"r2", "oci-a", "oci-b"} {
		mem := s3mem.New()
		if err := mem.CreateBucket("store"); err != nil {
			t.Fatal(err)
		}
		fake := gofakes3.New(mem, gofakes3.WithTimeSkewLimit(0))
		ts := httptest.NewServer(fake.Server())
		t.Cleanup(ts.Close)
		h.fakes[name] = mem
		h.endpoints[name] = ts.URL
	}
	h.app, h.url = h.open(o.dsn)
	h.s3 = h.client("app", "app-secret")
	return h
}

// open builds a krems3 App on dsn against the harness's fake backends and
// serves it, returning the app and its URL.
func (h *harness) open(dsn string) (*app.App, string) {
	t, o := h.t, h.o
	yaml := fmt.Sprintf(`
database: {dsn: %q}
auth:
  keys: [{access_key: app, secret_key: app-secret}]
buckets: [images, docs]
backends:
  - {name: r2, tier: hot, endpoint: %q, region: auto, bucket: store, access_key_id: k, secret_access_key: s,
     quota_bytes: %s, unmetered: [DeleteObject], request_pools: %s}
  - {name: oci-a, tier: cold, endpoint: %q, bucket: store, access_key_id: k, secret_access_key: s, quota_bytes: %s}
  - {name: oci-b, tier: cold, endpoint: %q, bucket: store, access_key_id: k, secret_access_key: s, quota_bytes: %s}
`, dsn, h.endpoints["r2"], o.hotQuota, o.hotPools, h.endpoints["oci-a"], o.coldQuota, h.endpoints["oci-b"], o.coldQuota) + o.extra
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
	srv := httptest.NewServer(a.Gateway)
	t.Cleanup(srv.Close)
	return a, srv.URL
}

func (h *harness) client(ak, sk string) *s3.Client {
	return s3.New(s3.Options{
		Region:           "us-east-1",
		Credentials:      credentials.NewStaticCredentialsProvider(ak, sk, ""),
		BaseEndpoint:     aws.String(h.url),
		UsePathStyle:     true,
		RetryMaxAttempts: 1,
	})
}

// backendKeys lists what a fake backend physically holds.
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

func (h *harness) runJobs() {
	h.t.Helper()
	if _, err := h.app.Jobs.RunOnce(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) put(key, body string) *s3.PutObjectOutput {
	h.t.Helper()
	out, err := h.s3.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String("images"), Key: aws.String(key), Body: strings.NewReader(body),
	})
	if err != nil {
		h.t.Fatalf("put %s: %v", key, err)
	}
	return out
}

func (h *harness) get(key string) string {
	h.t.Helper()
	out, err := h.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key)})
	if err != nil {
		h.t.Fatalf("get %s: %v", key, err)
	}
	defer out.Body.Close()
	b, _ := io.ReadAll(out.Body)
	return string(b)
}

func apiCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPutGetHeadDelete(t *testing.T) {
	for _, h := range harnesses(t, opts{}) {
		ctx := context.Background()
		key := "photos/2024/고양이 (1)+.jpg"
		out, err := h.s3.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("images"), Key: aws.String(key), Body: strings.NewReader("meow meow"),
			ContentType: aws.String("image/jpeg"), CacheControl: aws.String("max-age=60"),
			Metadata: map[string]string{"owner": "yj"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToString(out.ETag) != `"`+md5hex("meow meow")+`"` {
			t.Errorf("etag %s", aws.ToString(out.ETag))
		}

		keys := h.backendKeys("r2")
		if len(keys) != 1 {
			t.Fatalf("r2 holds %v", keys)
		}
		p, ok := pathfmt.Parse(keys[0])
		if !ok || p.Bucket != "images" || p.Key != key || !strings.HasPrefix(keys[0], "images/photos/2024/") || !strings.HasSuffix(keys[0], "_고양이 (1)+.jpg") {
			t.Fatalf("stored path %q parsed %+v", keys[0], p)
		}

		g, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(g.Body)
		g.Body.Close()
		if string(body) != "meow meow" || aws.ToString(g.ContentType) != "image/jpeg" || aws.ToString(g.CacheControl) != "max-age=60" || g.Metadata["owner"] != "yj" {
			t.Fatalf("get: %q %s %s %v", body, aws.ToString(g.ContentType), aws.ToString(g.CacheControl), g.Metadata)
		}

		hd, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String(key)})
		if err != nil || aws.ToInt64(hd.ContentLength) != 9 {
			t.Fatalf("head %v %v", hd, err)
		}

		rg, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key), Range: aws.String("bytes=5-8")})
		if err != nil {
			t.Fatal(err)
		}
		part, _ := io.ReadAll(rg.Body)
		rg.Body.Close()
		if string(part) != "meow" || aws.ToString(rg.ContentRange) != "bytes 5-8/9" {
			t.Fatalf("range: %q %s", part, aws.ToString(rg.ContentRange))
		}

		if _, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key), IfNoneMatch: out.ETag}); err == nil || !strings.Contains(err.Error(), "304") {
			t.Fatalf("If-None-Match: %v", err)
		}

		if _, err := h.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("images"), Key: aws.String(key)}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key)}); apiCode(err) != "NoSuchKey" {
			t.Fatalf("after delete: %v", err)
		}
		h.runJobs()
		if keys := h.backendKeys("r2"); len(keys) != 0 {
			t.Fatalf("r2 still holds %v", keys)
		}
		used, _ := h.app.Store.UsedBytes(ctx)
		if used["r2"] != 0 {
			t.Fatalf("used %v", used)
		}
	}
}

// harnesses returns a SQLite harness, plus a MySQL one when
// KREMS3_TEST_MYSQL_DSN is set.
func harnesses(t *testing.T, o opts) []*harness {
	hs := []*harness{newHarness(t, o)}
	if dsn := os.Getenv("KREMS3_TEST_MYSQL_DSN"); dsn != "" {
		o.dsn = dsn
		h := newHarness(t, o)
		h.wipe()
		hs = append(hs, h)
	}
	return hs
}

func (h *harness) wipe() {
	db := h.app.Store
	ctx := context.Background()
	for _, b := range []string{"images", "docs"} {
		for {
			out, err := h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b)})
			if err != nil {
				h.t.Fatal(err)
			}
			if len(out.Contents) == 0 {
				break
			}
			for _, c := range out.Contents {
				h.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b), Key: c.Key})
			}
		}
	}
	h.runJobs()
	// Uploads, reservations and jobs an earlier test left behind point at
	// fake backends that are gone, so they cannot be finished through the
	// API: drop them and recount.
	raw, err := sql.Open("mysql", strings.TrimPrefix(h.o.dsn, "mysql://"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer raw.Close()
	for _, tbl := range []string{"multipart_parts", "multipart_uploads", "intents", "jobs", "jobs_dead", "object_heat", "drains"} {
		if _, err := raw.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			h.t.Fatal(err)
		}
	}
	if _, _, err := db.RecomputeUsed(ctx); err != nil {
		h.t.Fatal(err)
	}
}

func TestOverwriteCleansOldCopy(t *testing.T) {
	h := newHarness(t, opts{})
	h.put("a.txt", "one")
	h.put("a.txt", "two!")
	if got := h.get("a.txt"); got != "two!" {
		t.Fatalf("got %q", got)
	}
	if n := len(h.backendKeys("r2")); n != 2 {
		t.Fatalf("before cleanup r2 holds %d copies", n)
	}
	h.runJobs()
	keys := h.backendKeys("r2")
	if len(keys) != 1 {
		t.Fatalf("after cleanup r2 holds %v", keys)
	}
	used, _ := h.app.Store.UsedBytes(context.Background())
	if used["r2"] != 4 {
		t.Fatalf("used %v", used)
	}
}

func TestListObjects(t *testing.T) {
	for _, h := range harnesses(t, opts{}) {
		ctx := context.Background()
		for _, k := range []string{"a/1", "a/2", "a/b/3", "b", "c/4", "c/5", "d"} {
			h.put(k, k)
		}
		out, err := h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("images"), Delimiter: aws.String("/")})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(out.Contents, out.CommonPrefixes); got != "[b d] [a/ c/]" {
			t.Fatalf("delimited: %s", got)
		}

		var all []string
		p := s3.NewListObjectsV2Paginator(h.s3, &s3.ListObjectsV2Input{Bucket: aws.String("images"), Delimiter: aws.String("/"), MaxKeys: aws.Int32(1)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range page.Contents {
				all = append(all, aws.ToString(c.Key))
			}
			for _, c := range page.CommonPrefixes {
				all = append(all, aws.ToString(c.Prefix))
			}
		}
		if fmt.Sprint(all) != "[a/ b c/ d]" {
			t.Fatalf("paginated: %v", all)
		}

		out, err = h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("images"), Prefix: aws.String("a/")})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(out.Contents, nil); got != "[a/1 a/2 a/b/3] []" {
			t.Fatalf("prefix: %s", got)
		}

		v1, err := h.s3.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String("images"), Marker: aws.String("b"), Delimiter: aws.String("/")})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(v1.Contents, v1.CommonPrefixes); got != "[d] [c/]" {
			t.Fatalf("v1 marker: %s", got)
		}

		// Listing never touches a backend.
		before := h.app.Budget.Snapshot()["r2"]["requests_total"].Used
		h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("images")})
		if after := h.app.Budget.Snapshot()["r2"]["requests_total"].Used; after != before {
			t.Fatalf("list charged the backend: %d -> %d", before, after)
		}

		bs, err := h.s3.ListBuckets(ctx, &s3.ListBucketsInput{})
		if err != nil || len(bs.Buckets) != 2 {
			t.Fatalf("buckets %v %v", bs, err)
		}
	}
}

func names(objs []types.Object, prefixes []types.CommonPrefix) string {
	var a, b []string
	for _, o := range objs {
		a = append(a, aws.ToString(o.Key))
	}
	for _, p := range prefixes {
		b = append(b, aws.ToString(p.Prefix))
	}
	return fmt.Sprint(a) + " " + fmt.Sprint(b)
}

func TestOverflowToCold(t *testing.T) {
	h := newHarness(t, opts{hotQuota: "10B", coldQuota: "100B"})
	h.put("small", "12345")               // fits on r2
	h.put("big", strings.Repeat("x", 20)) // too big for r2: coldest with most room
	h.put("big2", strings.Repeat("y", 30))
	if n := len(h.backendKeys("r2")); n != 1 {
		t.Fatalf("r2 holds %d", n)
	}
	a, b := len(h.backendKeys("oci-a")), len(h.backendKeys("oci-b"))
	if a != 1 || b != 1 {
		t.Fatalf("cold spread oci-a=%d oci-b=%d (want one each: the second goes to the emptier one)", a, b)
	}
	if h.get("big2") != strings.Repeat("y", 30) {
		t.Fatal("read from cold failed")
	}
	_, err := h.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("huge"), Body: strings.NewReader(strings.Repeat("z", 200))})
	if apiCode(err) != "InsufficientStorage" {
		t.Fatalf("no room anywhere: %v", err)
	}
}

func TestBudgetSlowDown(t *testing.T) {
	h := newHarness(t, opts{hotPools: `[{name: class_b, ops: [GetObject], limit: 1}]`})
	h.put("k", "v")
	h.get("k")
	_, err := h.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String("k")})
	if apiCode(err) != "SlowDown" {
		t.Fatalf("second get: %v", err)
	}
	// HEAD is answered from the database and still works.
	if _, err := h.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("k")}); err != nil {
		t.Fatal(err)
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, opts{})
	ctx := context.Background()
	_, err := h.client("app", "wrong").PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("x"), Body: strings.NewReader("x")})
	if apiCode(err) != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
	_, err = h.client("nobody", "x").ListBuckets(ctx, &s3.ListBucketsInput{})
	if apiCode(err) != "InvalidAccessKeyId" {
		t.Fatalf("unknown key: %v", err)
	}
	resp, err := http.Get(h.url + "/images/x")
	if err != nil || resp.StatusCode != 403 {
		t.Fatalf("anonymous: %v %v", resp, err)
	}

	h.put("shared.txt", "hello presigned")
	ps, err := s3.NewPresignClient(h.s3).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String("shared.txt")}, s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = http.Get(ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "hello presigned" {
		t.Fatalf("presigned: %d %q", resp.StatusCode, b)
	}
	// A presigned upload cannot be turned into a copy of another object.
	put, err := s3.NewPresignClient(h.s3).PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("upload.txt")}, s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for source, want := range map[string]int{"/images/shared.txt": 403, "": 200} {
		req, _ := http.NewRequest("PUT", put.URL, strings.NewReader(""))
		if source != "" {
			req.Header.Set("X-Amz-Copy-Source", source)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("presigned PUT with copy source %q: %d, want %d", source, resp.StatusCode, want)
		}
	}
	if _, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("nope"), Key: aws.String("x")}); apiCode(err) != "NoSuchBucket" {
		t.Fatalf("unknown bucket: %v", err)
	}
}

func TestCopyAndBatchDelete(t *testing.T) {
	h := newHarness(t, opts{})
	ctx := context.Background()
	h.put("src.txt", "copy me")
	out, err := h.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("dst 1.txt"), CopySource: aws.String("images/src.txt")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.CopyObjectResult.ETag) != `"`+md5hex("copy me")+`"` {
		t.Fatalf("copy etag %s", aws.ToString(out.CopyObjectResult.ETag))
	}
	g, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("dst 1.txt")})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(g.Body)
	if string(b) != "copy me" {
		t.Fatalf("copied %q", b)
	}
	_, err = h.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("images"), Key: aws.String("src.txt"), CopySource: aws.String("images/src.txt")})
	if apiCode(err) != "InvalidRequest" {
		t.Fatalf("copy to self: %v", err)
	}

	h.put("x1", "1")
	h.put("x2", "2")
	del, err := h.s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("images"), Delete: &types.Delete{
		Objects: []types.ObjectIdentifier{{Key: aws.String("x1")}, {Key: aws.String("x2")}, {Key: aws.String("never")}},
	}})
	if err != nil || len(del.Deleted) != 3 {
		t.Fatalf("delete objects %v %v", del, err)
	}
	h.runJobs()
	if keys := h.backendKeys("r2"); len(keys) != 2 { // src.txt and the copy
		t.Fatalf("r2 holds %v", keys)
	}
}

func TestChecksums(t *testing.T) {
	h := newHarness(t, opts{})
	ctx := context.Background()

	// The SDK computes and sends a CRC32 itself; krems3 checks it.
	if _, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("ok"), Body: strings.NewReader("data"), ChecksumAlgorithm: types.ChecksumAlgorithmCrc32}); err != nil {
		t.Fatal(err)
	}
	_, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("bad"), Body: strings.NewReader("data"), ChecksumCRC32: aws.String("AAAAAA==")})
	if apiCode(err) != "BadDigest" {
		t.Fatalf("bad crc: %v", err)
	}
	if _, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("bad")}); err == nil {
		t.Fatal("object with a bad checksum was committed")
	}
	h.runJobs()
	if keys := h.backendKeys("r2"); len(keys) != 1 {
		t.Fatalf("r2 holds %v", keys)
	}
	used, _ := h.app.Store.UsedBytes(ctx)
	if used["r2"] != 4 {
		t.Fatalf("reservation leaked: %v", used)
	}

	// A body the SDK cannot seek is sent aws-chunked with a trailing
	// checksum (STREAMING-UNSIGNED-PAYLOAD-TRAILER), which the SDK only does
	// over TLS.
	tlsSrv := httptest.NewTLSServer(h.app.Gateway)
	defer tlsSrv.Close()
	tc := s3.New(s3.Options{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("app", "app-secret", ""),
		BaseEndpoint: aws.String(tlsSrv.URL), UsePathStyle: true, RetryMaxAttempts: 1, HTTPClient: tlsSrv.Client(),
	})
	body := bytes.Repeat([]byte("0123456789"), 100_000)
	for _, alg := range []types.ChecksumAlgorithm{types.ChecksumAlgorithmCrc32, types.ChecksumAlgorithmCrc32c, types.ChecksumAlgorithmCrc64nvme, types.ChecksumAlgorithmSha256} {
		key := "stream-" + string(alg)
		_, err = tc.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("images"), Key: aws.String(key), Body: io.NopCloser(bytes.NewReader(body)),
			ContentLength: aws.Int64(int64(len(body))), ChecksumAlgorithm: alg,
		})
		if err != nil {
			t.Fatalf("streamed put %s: %v", alg, err)
		}
		if got := h.get(key); got != string(body) {
			t.Fatalf("streamed body mismatch %s (%d bytes)", alg, len(got))
		}
	}
}

// rawPut sends a hand-built aws-chunked PUT, signing the headers with the
// harness key and, for the signed variant, every chunk.
func (h *harness) rawPut(key, payloadHash string, chunks []string, trailer string, tamper bool) *http.Response {
	h.t.Helper()
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	decoded := 0
	for _, c := range chunks {
		decoded += len(c)
	}
	u, _ := url.Parse(h.url + "/images/" + key)
	req, _ := http.NewRequest("PUT", u.String(), nil)
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(decoded))
	if trailer != "" {
		req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	}
	s := &sigv4.Signer{Credentials: sigv4.Credentials{AccessKey: "app", SecretKey: "app-secret"}, Region: "us-east-1", Now: func() time.Time { return now }}
	s.Sign(req, payloadHash)
	seed := req.Header.Get("Authorization")[strings.LastIndex(req.Header.Get("Authorization"), "=")+1:]
	key4 := sigv4.SigningKey("app-secret", date, "us-east-1", "s3")
	scope := date + "/us-east-1/s3/aws4_request"
	signed := payloadHash == sigv4.StreamingSigned
	prev := seed
	var body bytes.Buffer
	for _, c := range append(chunks, "") {
		ext := ""
		if signed {
			sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + amzDate + "\n" + scope + "\n" + prev + "\n" + sigv4.EmptySHA256 + "\n" + sigv4.SHA256Hex([]byte(c))
			m := hmac.New(sha256.New, key4)
			m.Write([]byte(sts))
			prev = hex.EncodeToString(m.Sum(nil))
			ext = ";chunk-signature=" + prev
		}
		data := c
		if tamper && c != "" {
			data = "X" + c[1:]
		}
		fmt.Fprintf(&body, "%x%s\r\n", len(c), ext)
		if c != "" {
			body.WriteString(data + "\r\n")
		}
	}
	if trailer != "" && trailer != "-" { // "-" announces a trailer but leaves it out
		body.WriteString("x-amz-checksum-crc32:" + trailer + "\r\n")
	}
	body.WriteString("\r\n")
	req.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
	req.ContentLength = int64(body.Len())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func TestRawChunkedUploads(t *testing.T) {
	h := newHarness(t, opts{})
	ctx := context.Background()
	check := func(name string, resp *http.Response, wantStatus int, wantCode string) {
		t.Helper()
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != wantStatus || (wantCode != "" && !strings.Contains(string(b), "<Code>"+wantCode+"</Code>")) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	check("signed chunks", h.rawPut("signed", sigv4.StreamingSigned, []string{"hello ", "world"}, "", false), 200, "")
	if got := h.get("signed"); got != "hello world" {
		t.Fatalf("signed body %q", got)
	}
	check("tampered chunk", h.rawPut("tampered", sigv4.StreamingSigned, []string{"hello ", "world"}, "", true), 403, "SignatureDoesNotMatch")
	check("good trailer", h.rawPut("trailer-ok", sigv4.StreamingUnsignedTrailer, []string{"hello"}, "NhCmhg==", false), 200, "")
	check("bad trailer", h.rawPut("trailer-bad", sigv4.StreamingUnsignedTrailer, []string{"hello"}, "AAAAAA==", false), 400, "BadDigest")
	check("no trailer announced", h.rawPut("no-trailer", sigv4.StreamingUnsignedTrailer, []string{"hello"}, "", false), 200, "")
	check("announced trailer missing", h.rawPut("trailer-missing", sigv4.StreamingUnsignedTrailer, []string{"hello"}, "-", false), 400, "InvalidRequest")

	for _, k := range []string{"tampered", "trailer-bad", "trailer-missing"} {
		if _, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String(k)}); err == nil {
			t.Errorf("%s was committed", k)
		}
	}
	h.runJobs()
	if keys := h.backendKeys("r2"); len(keys) != 3 {
		t.Fatalf("r2 holds %v", keys)
	}
}
