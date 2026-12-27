package console_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

type objectDetail struct {
	Key         string            `json:"key"`
	Size        int64             `json:"size"`
	ETag        string            `json:"etag"`
	ContentType string            `json:"content_type"`
	Backend     string            `json:"backend"`
	Tier        string            `json:"tier"`
	CreatedAt   int64             `json:"created_at"`
	UpdatedAt   int64             `json:"updated_at"`
	LastReadAt  int64             `json:"last_read_at"`
	Bucket      string            `json:"bucket"`
	SHA256      string            `json:"sha256"`
	Path        string            `json:"path"`
	Meta        map[string]string `json:"meta"`
}

type listing struct {
	Prefixes   []string       `json:"prefixes"`
	Objects    []objectDetail `json:"objects"`
	NextMarker string         `json:"next_marker"`
	Truncated  bool           `json:"truncated"`
}

func objPath(endpoint, bucket, key string) string {
	return endpoint + "?bucket=" + url.QueryEscape(bucket) + "&key=" + url.QueryEscape(key)
}

func hexMD5(s string) string    { m := md5.Sum([]byte(s)); return hex.EncodeToString(m[:]) }
func hexSHA256(s string) string { m := sha256.Sum256([]byte(s)); return hex.EncodeToString(m[:]) }

func TestObjectLifecycle(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		key := "photos/2024/고양이 (1)+?.jpg"
		body := "meow meow"

		var d objectDetail
		c.expect(201, "PUT", objPath("/api/object", "images", key), body, "Content-Type", "image/jpeg").decode(t, &d)
		if d.Key != key || d.Bucket != "images" || d.Size == 0 || d.Size != int64(len(body)) || d.ETag != hexMD5(body) || d.SHA256 != hexSHA256(body) ||
			d.ContentType != "image/jpeg" || d.Backend != "r2" || d.Tier != "hot" || d.CreatedAt == 0 || d.UpdatedAt == 0 || d.Meta == nil ||
			!strings.HasPrefix(d.Path, "images/photos/2024/") || !strings.HasSuffix(d.Path, "_고양이 (1)+?.jpg") {
			t.Fatalf("put: %+v", d)
		}
		if keys := h.backendKeys("r2"); len(keys) != 1 || keys[0] != d.Path {
			t.Fatalf("r2 holds %v", keys)
		}
		// It went through the gateway: S3 clients see it.
		out, err := h.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("images"), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(out.Body)
		out.Body.Close()
		if string(got) != body || aws.ToString(out.ContentType) != "image/jpeg" {
			t.Fatalf("via S3: %q %s", got, aws.ToString(out.ContentType))
		}

		var l listing
		c.expect(200, "GET", "/api/objects?bucket=images&delimiter=/", nil).decode(t, &l)
		if len(l.Prefixes) != 1 || l.Prefixes[0] != "photos/" || len(l.Objects) != 0 || l.Truncated || l.NextMarker != "" {
			t.Fatalf("root listing %+v", l)
		}
		c.expect(200, "GET", "/api/objects?bucket=images&delimiter=/&prefix="+url.QueryEscape("photos/2024/"), nil).decode(t, &l)
		if len(l.Prefixes) != 0 || len(l.Objects) != 1 || l.Objects[0].Key != key || l.Objects[0].Tier != "hot" || l.Objects[0].Size != 9 {
			t.Fatalf("folder listing %+v", l)
		}
		c.expect(200, "GET", "/api/objects?bucket=docs", nil).decode(t, &l)
		if l.Prefixes == nil || l.Objects == nil || len(l.Objects) != 0 {
			t.Fatalf("empty listing must use empty arrays: %+v", l)
		}

		var d2 objectDetail
		c.expect(200, "GET", objPath("/api/object", "images", key), nil).decode(t, &d2)
		if d2.Path != d.Path || d2.SHA256 != d.SHA256 || d2.Bucket != "images" {
			t.Fatalf("detail %+v", d2)
		}

		r := c.expect(200, "GET", objPath("/api/object/download", "images", key), nil)
		if string(r.body) != body || r.header.Get("Content-Type") != "image/jpeg" || r.header.Get("Content-Length") != "9" ||
			r.header.Get("Content-Disposition") != "attachment; filename*=UTF-8''%EA%B3%A0%EC%96%91%EC%9D%B4%20%281%29+%3F.jpg" {
			t.Fatalf("download: %v %q", r.header, r.body)
		}

		// Overwrite keeps the key, moves it to a new path, and queues the old one.
		c.expect(201, "PUT", objPath("/api/object", "images", key), "purr", "Content-Type", "image/png").decode(t, &d2)
		if d2.Path == d.Path || d2.Size != 4 || d2.ContentType != "image/png" {
			t.Fatalf("overwrite %+v", d2)
		}
		c.expect(204, "DELETE", objPath("/api/object", "images", key), nil)
		c.expectErr(404, "not_found", "GET", objPath("/api/object", "images", key), nil)
		c.expectErr(404, "not_found", "DELETE", objPath("/api/object", "images", key), nil)
		c.expectErr(404, "not_found", "GET", objPath("/api/object/download", "images", key), nil)
		h.runJobs()
		if keys := h.backendKeys("r2"); len(keys) != 0 {
			t.Fatalf("r2 still holds %v", keys)
		}

		// An empty object is fine; a key at a folder boundary downloads as "download".
		c.expect(201, "PUT", objPath("/api/object", "images", "dir/"), "")
		if r := c.expect(200, "GET", objPath("/api/object/download", "images", "dir/"), nil); len(r.body) != 0 ||
			r.header.Get("Content-Disposition") != "attachment; filename*=UTF-8''download" || r.header.Get("Content-Type") != "binary/octet-stream" {
			t.Fatalf("empty download: %v", r.header)
		}

		c.expectErr(400, "invalid", "PUT", "/api/object?bucket=images", "x")
		c.expectErr(400, "invalid", "GET", "/api/object?key=a", nil)
		c.expectErr(404, "not_found", "PUT", objPath("/api/object", "nope", "a"), "x")
		c.expectErr(404, "not_found", "GET", "/api/objects?bucket=nope", nil)
		c.expectErr(400, "invalid", "GET", "/api/objects?bucket=images&limit=-1", nil)
		c.expectErr(400, "invalid", "PUT", objPath("/api/object", "images", "a"), "abc", "Content-MD5", "AAAAAAAAAAAAAAAAAAAAAA==")
		c.expectErr(400, "invalid", "PUT", objPath("/api/object", "images", strings.Repeat("k", 1100)), "x")

		// No Content-Length (chunked transfer) is refused.
		req, _ := http.NewRequest("PUT", h.url+objPath("/api/object", "images", "chunked"), io.MultiReader(strings.NewReader("abc")))
		req.Header.Set("X-Krems3-Console", "1")
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("chunked PUT: %d", resp.StatusCode)
		}
	})
}

// A viewer may not use up the monthly requests the applications live on.
func TestViewerDownloadsAreLimited(t *testing.T) {
	const file = "/api/object/download?bucket=images&key=a.txt"
	start := func(t *testing.T, o opts) (h *harness, admin, viewer *client) {
		h = newHarness(t, o, sqliteDSN(t))
		admin = h.admin()
		admin.expect(201, "PUT", "/api/object?bucket=images&key=a.txt", "hello")
		viewer, _ = h.newUser(admin, "eve", "viewer")
		return h, admin, viewer
	}
	t.Run("per day", func(t *testing.T) {
		h, admin, viewer := start(t, opts{})
		for range 500 {
			viewer.expect(200, "GET", file, nil)
		}
		if r := viewer.expect(429, "GET", file, nil); r.code(t) != "slow_down" || r.header.Get("Retry-After") == "" {
			t.Fatalf("%v %s", r.header, r.body)
		}
		viewer.expect(200, "HEAD", file, nil) // costs the backend nothing
		admin.expect(200, "GET", file, nil)
		h.clock.advance(11 * time.Hour)
		viewer.expect(429, "GET", file, nil)
		h.clock.advance(13*time.Hour + time.Minute)
		viewer, _ = h.login("eve", "eve-password")
		viewer.expect(200, "GET", file, nil)
	})
	t.Run("reserve", func(t *testing.T) {
		_, admin, viewer := start(t, opts{hotPools: "[{name: reads, ops: [GetObject], limit: 10}]"})
		for range 8 {
			viewer.expect(200, "GET", file, nil)
		}
		viewer.expectErr(429, "slow_down", "GET", file, nil)
		admin.expect(200, "GET", file, nil)
	})
	t.Run("missing", func(t *testing.T) {
		_, _, viewer := start(t, opts{})
		viewer.expectErr(404, "not_found", "GET", "/api/object/download?bucket=images&key=nope", nil)
	})
}

func TestObjectPaging(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		want := []string{"a/1", "a/2", "b", "c/1", "d"}
		for _, k := range want {
			c.expect(201, "PUT", objPath("/api/object", "docs", k), k)
		}
		var keys []string
		marker := ""
		for pages := 0; ; pages++ {
			var l listing
			c.expect(200, "GET", "/api/objects?bucket=docs&limit=2&marker="+url.QueryEscape(marker), nil).decode(t, &l)
			for _, o := range l.Objects {
				keys = append(keys, o.Key)
			}
			if !l.Truncated {
				break
			}
			if l.NextMarker == "" || pages > 5 {
				t.Fatalf("page %+v", l)
			}
			marker = l.NextMarker
		}
		if strings.Join(keys, ",") != strings.Join(want, ",") {
			t.Fatalf("paged keys %v", keys)
		}
		// With a delimiter, folders count as entries and resume after themselves.
		var got []string
		marker = ""
		for {
			var l listing
			c.expect(200, "GET", "/api/objects?bucket=docs&delimiter=/&limit=1&marker="+url.QueryEscape(marker), nil).decode(t, &l)
			got = append(got, l.Prefixes...)
			for _, o := range l.Objects {
				got = append(got, o.Key)
			}
			if !l.Truncated {
				break
			}
			marker = l.NextMarker
		}
		if strings.Join(got, ",") != "a/,b,c/,d" {
			t.Fatalf("delimited pages %v", got)
		}

		var buckets []struct {
			Name        string `json:"name"`
			ObjectCount int64  `json:"object_count"`
			Bytes       int64  `json:"bytes"`
		}
		c.expect(200, "GET", "/api/buckets", nil).decode(t, &buckets)
		if len(buckets) != 2 || buckets[0].Name != "images" || buckets[0].ObjectCount != 0 || buckets[1].Name != "docs" ||
			buckets[1].ObjectCount != 5 || buckets[1].Bytes != 3+3+1+3+1 {
			t.Fatalf("buckets %+v", buckets)
		}
	})
}

func TestMultiDelete(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		odd := "ctl\x01key" // XML 1.0 cannot carry it
		for _, k := range []string{"a.txt", "b.txt", odd, "keep.txt"} {
			c.expect(201, "PUT", objPath("/api/object", "images", k), "x")
		}
		var res struct {
			Deleted []string `json:"deleted"`
			Errors  []struct {
				Key   string `json:"key"`
				Error string `json:"error"`
			} `json:"errors"`
		}
		c.expect(200, "POST", "/api/objects/delete", map[string]any{"bucket": "images", "keys": []string{"a.txt", odd, "b.txt", "missing"}}).decode(t, &res)
		sort.Strings(res.Deleted)
		if strings.Join(res.Deleted, ",") != strings.Join([]string{"a.txt", "b.txt", odd, "missing"}, ",") || res.Errors == nil || len(res.Errors) != 0 {
			t.Fatalf("multi-delete %+v", res)
		}
		var l listing
		c.expect(200, "GET", "/api/objects?bucket=images", nil).decode(t, &l)
		if len(l.Objects) != 1 || l.Objects[0].Key != "keep.txt" {
			t.Fatalf("left %+v", l)
		}
		h.runJobs()
		if keys := h.backendKeys("r2"); len(keys) != 1 {
			t.Fatalf("r2 holds %v", keys)
		}

		c.expectErr(400, "invalid", "POST", "/api/objects/delete", map[string]any{"bucket": "images", "keys": []string{}})
		many := make([]string, 1001)
		for i := range many {
			many[i] = strconv.Itoa(i)
		}
		c.expectErr(400, "invalid", "POST", "/api/objects/delete", map[string]any{"bucket": "images", "keys": many})
		c.expectErr(404, "not_found", "POST", "/api/objects/delete", map[string]any{"bucket": "nope", "keys": []string{"a"}})
		c.expectErr(400, "invalid", "POST", "/api/objects/delete", map[string]any{"keys": []string{"a"}})
	})
}

type upload struct {
	UploadID  string `json:"upload_id"`
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	Backend   string `json:"backend"`
	CreatedAt int64  `json:"created_at"`
	Parts     int    `json:"parts"`
	Bytes     int64  `json:"bytes"`
	HintBytes int64  `json:"hint_bytes"`
}

func TestUploadsListAndAbort(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		ctx := context.Background()
		c := h.admin()
		create := func(bucket, key string, meta map[string]string) string {
			out, err := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), Metadata: meta})
			if err != nil {
				t.Fatal(err)
			}
			return aws.ToString(out.UploadId)
		}
		first := create("images", "videos/big.bin", nil)
		for n, size := range []int{1024, 2048} {
			if _, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("images"), Key: aws.String("videos/big.bin"), UploadId: aws.String(first),
				PartNumber: aws.Int32(int32(n + 1)), Body: bytes.NewReader(make([]byte, size))}); err != nil {
				t.Fatal(err)
			}
		}
		// The second announces its size (multipart size hint): the console shows it,
		// and aborting it from the console gives the reservation back at once.
		const hint = 10 << 20
		usedBeforeHint := h.used("r2")
		second := create("docs", "report.pdf", map[string]string{"krems3-size": strconv.Itoa(hint)})
		if got := h.used("r2") - usedBeforeHint; got != hint {
			t.Fatalf("hinted upload reserved %d, want %d", got, hint)
		}

		var list []upload
		c.expect(200, "GET", "/api/uploads", nil).decode(t, &list)
		if len(list) != 2 || list[0].UploadID != first || list[1].UploadID != second {
			t.Fatalf("uploads %+v", list)
		}
		if u := list[0]; u.Bucket != "images" || u.Key != "videos/big.bin" || u.Backend != "r2" || u.Parts != 2 || u.Bytes != 3072 || u.HintBytes != 0 || u.CreatedAt == 0 {
			t.Fatalf("upload %+v", u)
		}
		if u := list[1]; u.Parts != 0 || u.Bytes != 0 || u.HintBytes != hint {
			t.Fatalf("upload %+v", u)
		}
		c.expect(200, "GET", "/api/uploads?bucket=docs", nil).decode(t, &list)
		if len(list) != 1 || list[0].UploadID != second {
			t.Fatalf("docs uploads %+v", list)
		}
		c.expectErr(404, "not_found", "GET", "/api/uploads?bucket=nope", nil)

		var ov overview
		c.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if ov.Uploads.InProgress != 2 || ov.Uploads.Bytes != 3072 {
			t.Fatalf("overview uploads %+v", ov.Uploads)
		}

		c.expect(204, "DELETE", "/api/uploads/"+first, nil)
		c.expectErr(404, "not_found", "DELETE", "/api/uploads/"+first, nil)
		c.expectErr(404, "not_found", "DELETE", "/api/uploads/no-such-upload", nil)
		c.expect(200, "GET", "/api/uploads", nil).decode(t, &list)
		if len(list) != 1 || list[0].UploadID != second {
			t.Fatalf("after abort %+v", list)
		}
		// It went through AbortMultipartUpload: S3 clients see it gone, and the job finishes it.
		_, err := h.s3.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("images"), Key: aws.String("videos/big.bin"), UploadId: aws.String(first)})
		var ae smithy.APIError
		if !errors.As(err, &ae) || ae.ErrorCode() != "NoSuchUpload" {
			t.Fatalf("ListParts after abort: %v", err)
		}
		before := h.used("r2")
		h.runJobs()
		if after := h.used("r2"); before-after != 3072 {
			t.Fatalf("used %d -> %d", before, after)
		}
		before = h.used("r2")
		c.expect(204, "DELETE", "/api/uploads/"+second, nil)
		if after := h.used("r2"); before-after != hint {
			t.Fatalf("aborting the hinted upload: used %d -> %d, want the %d-byte reservation back", before, after, hint)
		}
	})
}

func (h *harness) used(backend string) int64 {
	h.t.Helper()
	u, err := h.app.Store.UsedBytes(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return u[backend]
}

type job struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Backend   string `json:"backend"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Attempts  int    `json:"attempts"`
	NextAt    int64  `json:"next_at"`
	LastError string `json:"last_error"`
	CreatedAt int64  `json:"created_at"`
	DiedAt    int64  `json:"died_at"`
}

type jobPage struct {
	Items []job `json:"items"`
	Total int64 `json:"total"`
}

func TestDeadJobs(t *testing.T) {
	forEachDB(t, opts{extra: "jobs: {max_attempts: 1}\n"}, func(t *testing.T, h *harness) {
		c := h.admin()
		var d objectDetail
		c.expect(201, "PUT", objPath("/api/object", "images", "a.txt"), "aaaa").decode(t, &d)
		c.expect(201, "PUT", objPath("/api/object", "images", "b.txt"), "bb")
		c.expect(204, "DELETE", objPath("/api/object", "images", "a.txt"), nil)

		var p jobPage
		c.expect(200, "GET", "/api/jobs", nil).decode(t, &p)
		if p.Total != 1 || len(p.Items) != 1 || p.Items[0].Kind != "delete" || p.Items[0].Path != d.Path || p.Items[0].Bytes != 4 ||
			p.Items[0].NextAt == 0 || p.Items[0].DiedAt != 0 || p.Items[0].Backend != "r2" {
			t.Fatalf("queued %+v", p)
		}

		h.flaky["r2"].fail.Store(true)
		h.runJobs()
		c.expect(200, "GET", "/api/jobs?state=queued", nil).decode(t, &p)
		if p.Total != 0 || len(p.Items) != 0 {
			t.Fatalf("queued after failure %+v", p)
		}
		c.expect(200, "GET", "/api/jobs?state=dead", nil).decode(t, &p)
		if p.Total != 1 || p.Items[0].DiedAt == 0 || p.Items[0].NextAt != 0 || p.Items[0].LastError == "" || p.Items[0].Attempts != 1 {
			t.Fatalf("dead %+v", p)
		}
		dead := p.Items[0]
		var ov overview
		c.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if ov.Jobs.Queued != 0 || ov.Jobs.Dead != 1 {
			t.Fatalf("overview jobs %+v", ov.Jobs)
		}

		c.expect(204, "POST", "/api/jobs/dead/"+strconv.FormatInt(dead.ID, 10)+"/retry", nil)
		c.expectErr(404, "not_found", "POST", "/api/jobs/dead/"+strconv.FormatInt(dead.ID, 10)+"/retry", nil)
		c.expect(200, "GET", "/api/jobs?state=queued", nil).decode(t, &p)
		if p.Total != 1 || p.Items[0].ID != dead.ID || p.Items[0].Attempts != 0 || p.Items[0].DiedAt != 0 {
			t.Fatalf("retried %+v", p)
		}
		h.flaky["r2"].fail.Store(false)
		h.runJobs()
		c.expect(200, "GET", "/api/jobs", nil).decode(t, &p)
		if p.Total != 0 {
			t.Fatalf("still queued %+v", p)
		}
		if keys := h.backendKeys("r2"); len(keys) != 1 {
			t.Fatalf("r2 holds %v", keys)
		}
		if got := h.used("r2"); got != 2 {
			t.Fatalf("used %d", got)
		}

		// Discarding forgets the job but keeps its bytes counted.
		c.expect(204, "DELETE", objPath("/api/object", "images", "b.txt"), nil)
		h.flaky["r2"].fail.Store(true)
		h.runJobs()
		h.flaky["r2"].fail.Store(false)
		c.expect(200, "GET", "/api/jobs?state=dead", nil).decode(t, &p)
		if p.Total != 1 {
			t.Fatalf("dead %+v", p)
		}
		c.expect(204, "DELETE", "/api/jobs/dead/"+strconv.FormatInt(p.Items[0].ID, 10), nil)
		c.expectErr(404, "not_found", "DELETE", "/api/jobs/dead/"+strconv.FormatInt(p.Items[0].ID, 10), nil)
		c.expect(200, "GET", "/api/jobs?state=dead", nil).decode(t, &p)
		if p.Total != 0 || p.Items == nil {
			t.Fatalf("dead after discard %+v", p)
		}
		if got := h.used("r2"); got != 2 {
			t.Fatalf("used after discard %d", got)
		}

		c.expectErr(400, "invalid", "GET", "/api/jobs?state=done", nil)
		c.expectErr(400, "invalid", "GET", "/api/jobs?limit=x", nil)
		c.expectErr(404, "not_found", "POST", "/api/jobs/dead/abc/retry", nil)
	})
}

func TestJobPaging(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		for i := 0; i < 5; i++ {
			k := "k" + strconv.Itoa(i)
			c.expect(201, "PUT", objPath("/api/object", "images", k), "x")
			c.expect(204, "DELETE", objPath("/api/object", "images", k), nil)
		}
		var p jobPage
		c.expect(200, "GET", "/api/jobs?limit=2&offset=4", nil).decode(t, &p)
		if p.Total != 5 || len(p.Items) != 1 {
			t.Fatalf("page %+v", p)
		}
		c.expect(200, "GET", "/api/jobs?limit=9999", nil).decode(t, &p)
		if len(p.Items) != 5 {
			t.Fatalf("clamped page %+v", p)
		}
	})
}

func TestGatewayRefusals(t *testing.T) {
	forEachDB(t, opts{hotQuota: "16B", coldQuota: "16B"}, func(t *testing.T, h *harness) {
		c := h.admin()
		c.expectErr(507, "no_storage", "PUT", objPath("/api/object", "images", "big"), strings.Repeat("x", 20))
		var d objectDetail
		c.expect(201, "PUT", objPath("/api/object", "images", "small"), "fits").decode(t, &d)
		if d.Backend != "r2" {
			t.Fatalf("placed on %s", d.Backend)
		}
		c.expect(201, "PUT", objPath("/api/object", "images", "spill"), strings.Repeat("y", 15)).decode(t, &d)
		if d.Tier != "cold" {
			t.Fatalf("spill placed on %s (%s)", d.Backend, d.Tier)
		}
	})
	pools := "[{name: class_a, ops: [PutObject], limit: 2}, {name: class_b, ops: [GetObject], limit: 1}]"
	forEachDB(t, opts{hotPools: pools}, func(t *testing.T, h *harness) {
		c := h.admin()
		c.expect(201, "PUT", objPath("/api/object", "images", "a"), "aaa")
		c.expect(200, "GET", objPath("/api/object/download", "images", "a"), nil)
		c.expectErr(429, "slow_down", "GET", objPath("/api/object/download", "images", "a"), nil)
		// HEAD is answered from the database and costs no read.
		if r := c.expect(200, "HEAD", objPath("/api/object/download", "images", "a"), nil); r.header.Get("Content-Length") != "3" ||
			!strings.HasPrefix(r.header.Get("Content-Disposition"), "attachment;") {
			t.Fatalf("HEAD download: %v", r.header)
		}

		var ov overview
		c.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		r2 := ov.Backends[0]
		if r2.Name != "r2" || len(r2.Pools) != 2 || r2.Pools[0] != (pool{"class_a", 1, 2}) || r2.Pools[1] != (pool{"class_b", 1, 1}) ||
			r2.IngressBytes != 3 || r2.EgressBytes != 3 {
			t.Fatalf("r2 usage %+v", r2)
		}
		// class_a has one PUT left on r2; after that, writes go cold.
		var d objectDetail
		c.expect(201, "PUT", objPath("/api/object", "images", "b"), "b").decode(t, &d)
		c.expect(201, "PUT", objPath("/api/object", "images", "c"), "c").decode(t, &d)
		if d.Tier != "cold" {
			t.Fatalf("c placed on %s", d.Backend)
		}
	})
}

type pool struct {
	Name  string `json:"name"`
	Used  int64  `json:"used"`
	Limit int64  `json:"limit"`
}

type overview struct {
	Version   string   `json:"version"`
	StartedAt int64    `json:"started_at"`
	Database  string   `json:"database"`
	Buckets   []string `json:"buckets"`
	Backends  []struct {
		Name         string `json:"name"`
		Tier         string `json:"tier"`
		Endpoint     string `json:"endpoint"`
		Bucket       string `json:"bucket"`
		QuotaBytes   int64  `json:"quota_bytes"`
		UsedBytes    int64  `json:"used_bytes"`
		ObjectCount  int64  `json:"object_count"`
		ObjectBytes  int64  `json:"object_bytes"`
		Period       string `json:"period"`
		Pools        []pool `json:"pools"`
		IngressBytes int64  `json:"ingress_bytes"`
		EgressBytes  int64  `json:"egress_bytes"`
		Drain        *struct {
			State        string `json:"state"`
			MovedObjects int64  `json:"moved_objects"`
			Objects      int64  `json:"objects"`
			Jobs         int64  `json:"jobs"`
		} `json:"drain"`
	} `json:"backends"`
	Tiering struct {
		Enabled bool  `json:"enabled"`
		RanAt   int64 `json:"ran_at"`
	} `json:"tiering"`
	Jobs struct {
		Queued int64 `json:"queued"`
		Dead   int64 `json:"dead"`
	} `json:"jobs"`
	Uploads struct {
		InProgress int64 `json:"in_progress"`
		Bytes      int64 `json:"bytes"`
	} `json:"uploads"`
}

func TestOverview(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		c := h.admin()
		c.expect(201, "PUT", objPath("/api/object", "images", "a"), "12345")
		c.expect(201, "PUT", objPath("/api/object", "docs", "b"), "123")
		c.expect(201, "PUT", objPath("/api/object", "docs", "c"), "1")
		c.expect(204, "DELETE", objPath("/api/object", "docs", "c"), nil)

		r := c.expect(200, "GET", "/api/overview", nil)
		// Exactly the contract's keys, no more, no fewer.
		var raw map[string]any
		r.decode(t, &raw)
		if got := sortedKeys(raw); got != "backends,buckets,database,jobs,started_at,tiering,uploads,version" {
			t.Fatalf("overview keys %s", got)
		}
		b0 := raw["backends"].([]any)[0].(map[string]any)
		if got := sortedKeys(b0); got != "bucket,drain,egress_bytes,endpoint,ingress_bytes,name,object_bytes,object_count,period,pools,provider,quota_bytes,source,tier,used_bytes" {
			t.Fatalf("backend keys %s", got)
		}

		var ov overview
		r.decode(t, &ov)
		want := "sqlite"
		if strings.HasPrefix(h.dsn, "mysql://") {
			want = "mysql"
		}
		if ov.Version != "test" || ov.StartedAt != 1_700_000_000_000 || ov.Database != want || strings.Join(ov.Buckets, ",") != "images,docs" || len(ov.Backends) != 3 {
			t.Fatalf("overview %+v", ov)
		}
		r2, a := ov.Backends[0], ov.Backends[1]
		// used_bytes still counts the deleted copy until its job runs; object stats count live objects only.
		if r2.Name != "r2" || r2.Tier != "hot" || r2.Bucket != "store" || r2.QuotaBytes != 1<<30 || r2.UsedBytes != 9 ||
			r2.ObjectCount != 2 || r2.ObjectBytes != 8 || len(r2.Period) != 7 || r2.Pools == nil || len(r2.Pools) != 0 || r2.IngressBytes != 9 {
			t.Fatalf("r2 %+v", r2)
		}
		if a.Name != "oci-a" || a.Tier != "cold" || len(a.Pools) != 1 || a.Pools[0] != (pool{"all", 0, 45000}) || !strings.HasPrefix(a.Endpoint, "http://127.0.0.1") {
			t.Fatalf("oci-a %+v", a)
		}
		if ov.Jobs.Queued != 1 || ov.Jobs.Dead != 0 || ov.Uploads.InProgress != 0 {
			t.Fatalf("counts %+v %+v", ov.Jobs, ov.Uploads)
		}
		h.runJobs()
		c.expect(200, "GET", "/api/overview", nil).decode(t, &ov)
		if ov.Backends[0].UsedBytes != 8 || ov.Jobs.Queued != 0 {
			t.Fatalf("after jobs %+v %+v", ov.Backends[0], ov.Jobs)
		}
	})
}

func sortedKeys(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

func TestConfigRedacted(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		r := h.admin().expect(200, "GET", "/api/config", nil)
		for _, secret := range []string{"app-secret", "r2-secret", "oci-secret"} {
			if strings.Contains(string(r.body), secret) {
				t.Fatalf("config leaks %q: %s", secret, r.body)
			}
		}
		var cfg struct {
			Database struct {
				DSN string `json:"dsn"`
			} `json:"database"`
			Auth struct {
				Keys []struct {
					AccessKey string `json:"access_key"`
					SecretKey string `json:"secret_key"`
				} `json:"keys"`
			} `json:"auth"`
			Buckets  []string `json:"buckets"`
			Backends []struct {
				Name            string `json:"name"`
				AccessKeyID     string `json:"access_key_id"`
				SecretAccessKey string `json:"secret_access_key"`
				QuotaBytes      int64  `json:"quota_bytes"`
			} `json:"backends"`
			Console struct {
				Listen      string `json:"listen"`
				SessionIdle string `json:"session_idle"`
			} `json:"console"`
			Jobs struct {
				MaxAttempts int `json:"max_attempts"`
			} `json:"jobs"`
		}
		r.decode(t, &cfg)
		if len(cfg.Auth.Keys) != 1 || cfg.Auth.Keys[0].AccessKey != "app" || cfg.Auth.Keys[0].SecretKey != "••••••" {
			t.Fatalf("auth %+v", cfg.Auth)
		}
		if len(cfg.Backends) != 3 || cfg.Backends[0].AccessKeyID != "r2-key" || cfg.Backends[0].SecretAccessKey != "••••••" || cfg.Backends[0].QuotaBytes != 1<<30 {
			t.Fatalf("backends %+v", cfg.Backends)
		}
		if cfg.Console.Listen != ":9001" || cfg.Console.SessionIdle != "12h0m0s" || cfg.Jobs.MaxAttempts != 10 || len(cfg.Buckets) != 2 {
			t.Fatalf("config %+v", cfg)
		}
		if strings.HasPrefix(h.dsn, "mysql://") {
			if strings.Contains(cfg.Database.DSN, ":test@") || !strings.Contains(cfg.Database.DSN, ":••••••@") {
				t.Fatalf("dsn %q", cfg.Database.DSN)
			}
		} else if cfg.Database.DSN != h.dsn {
			t.Fatalf("sqlite dsn %q", cfg.Database.DSN)
		}
		// The loaded config itself is untouched.
		if h.app.Config.Backends[0].SecretAccessKey != "r2-secret" || h.app.Config.Auth.Keys[0].SecretKey != "app-secret" {
			t.Fatal("redaction changed the live config")
		}
	})
}

// The gateway's internal handler is only reachable in process: the public
// listener verifies every request, whatever it carries.
func TestInternalHandlerNotPublic(t *testing.T) {
	forEachDB(t, opts{}, func(t *testing.T, h *harness) {
		for _, hdr := range [][2]string{{}, {"X-Krems3-Console", "1"}, {"X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD"}} {
			req, _ := http.NewRequest("PUT", h.s3url+"/images/sneaky.txt", strings.NewReader("x"))
			if hdr[0] != "" {
				req.Header.Set(hdr[0], hdr[1])
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 403 || !strings.Contains(string(raw), "AccessDenied") {
				t.Fatalf("unsigned PUT with %v: %d %s", hdr, resp.StatusCode, raw)
			}
		}
		h.admin().expectErr(404, "not_found", "GET", objPath("/api/object", "images", "sneaky.txt"), nil)
	})
}
