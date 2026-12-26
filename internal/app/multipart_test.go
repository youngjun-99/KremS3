package app_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// multipartETag is what S3 reports for an object uploaded in parts.
func multipartETag(parts ...[]byte) string {
	sum := md5.New()
	for _, p := range parts {
		m := md5.Sum(p)
		sum.Write(m[:])
	}
	return hex.EncodeToString(sum.Sum(nil)) + "-" + strconv.Itoa(len(parts))
}

const mib = 1 << 20

func (h *harness) used(backend string) int64 {
	h.t.Helper()
	u, err := h.app.Store.UsedBytes(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return u[backend]
}

func TestMultipartWithUploader(t *testing.T) {
	for _, h := range harnesses(t, opts{extra: "multipart: {reserve: 1MiB}\n"}) {
		ctx := context.Background()
		data := randBytes(17 * mib)
		up := manager.NewUploader(h.s3, func(u *manager.Uploader) { u.PartSize = 5 * mib; u.Concurrency = 3 })
		out, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("videos/big.bin"), Body: bytes.NewReader(data), ContentType: aws.String("video/mp4")})
		if err != nil {
			t.Fatal(err)
		}
		want := multipartETag(data[:5*mib], data[5*mib:10*mib], data[10*mib:15*mib], data[15*mib:])
		if aws.ToString(out.ETag) != `"`+want+`"` {
			t.Errorf("etag %s, want %s", aws.ToString(out.ETag), want)
		}
		if got := h.get("videos/big.bin"); got != string(data) {
			t.Fatalf("content mismatch (%d bytes)", len(got))
		}
		hd, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("videos/big.bin")})
		if err != nil || aws.ToInt64(hd.ContentLength) != int64(len(data)) || aws.ToString(hd.ContentType) != "video/mp4" {
			t.Fatalf("head %v %v", hd, err)
		}
		keys := h.backendKeys("r2")
		if len(keys) != 1 || !strings.HasPrefix(keys[0], "images/videos/") || !strings.HasSuffix(keys[0], "_big.bin") {
			t.Fatalf("r2 holds %v", keys)
		}
		if got := h.used("r2"); got != int64(len(data)) {
			t.Fatalf("used %d, want %d", got, len(data))
		}
	}
}

func TestMultipartLifecycle(t *testing.T) {
	h := newHarness(t, opts{extra: "multipart: {reserve: 1MiB}\n"})
	ctx := context.Background()
	b, k := aws.String("images"), aws.String("parts.bin")
	cr, err := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: b, Key: k, Metadata: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	id := cr.UploadId
	p1, p2, p2b := randBytes(5*mib), randBytes(1*mib), randBytes(2*mib)
	part := func(n int32, data []byte) string {
		t.Helper()
		out, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: b, Key: k, UploadId: id, PartNumber: aws.Int32(n), Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatalf("part %d: %v", n, err)
		}
		return aws.ToString(out.ETag)
	}
	e1 := part(1, p1)
	part(2, p2)
	e2 := part(2, p2b) // replaces the first part 2
	if got := h.used("r2"); got != int64(len(p1)+len(p2b)) {
		t.Fatalf("used after re-upload %d", got)
	}

	lp, err := h.s3.ListParts(ctx, &s3.ListPartsInput{Bucket: b, Key: k, UploadId: id})
	if err != nil || len(lp.Parts) != 2 || aws.ToInt64(lp.Parts[1].Size) != int64(len(p2b)) || aws.ToString(lp.Parts[1].ETag) != e2 {
		t.Fatalf("list parts %+v %v", lp, err)
	}
	lu, err := h.s3.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: b})
	if err != nil || len(lu.Uploads) != 1 || aws.ToString(lu.Uploads[0].UploadId) != aws.ToString(id) {
		t.Fatalf("list uploads %+v %v", lu, err)
	}
	// In-progress uploads are not objects.
	if lo, _ := h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: b}); len(lo.Contents) != 0 {
		t.Fatalf("upload listed as object: %v", lo.Contents)
	}

	complete := func(parts ...types.CompletedPart) error {
		_, err := h.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: b, Key: k, UploadId: id,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
		return err
	}
	cp := func(n int32, etag string) types.CompletedPart {
		return types.CompletedPart{PartNumber: aws.Int32(n), ETag: aws.String(etag)}
	}
	if err := complete(cp(1, `"deadbeef"`)); apiCode(err) != "InvalidPart" {
		t.Fatalf("wrong etag: %v", err)
	}
	if err := complete(cp(2, e2), cp(1, e1)); apiCode(err) != "InvalidPartOrder" {
		t.Fatalf("out of order: %v", err)
	}
	if err := complete(cp(2, e2), cp(3, e2)); apiCode(err) != "InvalidPart" {
		t.Fatalf("missing part: %v", err)
	}

	// Complete with part 1 only: part 2's bytes are released.
	if err := complete(cp(1, e1)); err != nil {
		t.Fatal(err)
	}
	if got := h.get("parts.bin"); got != string(p1) {
		t.Fatal("content mismatch")
	}
	if got := h.used("r2"); got != int64(len(p1)) {
		t.Fatalf("used after complete %d", got)
	}
	if _, err := h.s3.ListParts(ctx, &s3.ListPartsInput{Bucket: b, Key: k, UploadId: id}); apiCode(err) != "NoSuchUpload" {
		t.Fatalf("parts after complete: %v", err)
	}

	// Abort: parts are discarded on the backend and their bytes released.
	cr2, _ := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: b, Key: aws.String("aborted.bin")})
	if _, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: b, Key: aws.String("aborted.bin"), UploadId: cr2.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(p2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s3.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: b, Key: aws.String("aborted.bin"), UploadId: cr2.UploadId}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: b, Key: aws.String("aborted.bin"), UploadId: cr2.UploadId, PartNumber: aws.Int32(2), Body: bytes.NewReader(p2)}); apiCode(err) != "NoSuchUpload" {
		t.Fatalf("part after abort: %v", err)
	}
	h.runJobs()
	if got := h.used("r2"); got != int64(len(p1)) {
		t.Fatalf("used after abort %d", got)
	}
	if lu, _ := h.s3.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: b}); len(lu.Uploads) != 0 {
		t.Fatalf("uploads left %v", lu.Uploads)
	}
}

func TestUploadPartCopy(t *testing.T) {
	h := newHarness(t, opts{extra: "multipart: {reserve: 1MiB}\n"})
	ctx := context.Background()
	src := randBytes(12 * mib)
	if _, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("src.bin"), Body: bytes.NewReader(src)}); err != nil {
		t.Fatal(err)
	}
	b, k := aws.String("docs"), aws.String("dst.bin")
	cr, err := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: b, Key: k})
	if err != nil {
		t.Fatal(err)
	}
	var parts []types.CompletedPart
	for i, rng := range []string{"bytes=0-6291455", "bytes=6291456-12582911"} {
		out, err := h.s3.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: b, Key: k, UploadId: cr.UploadId, PartNumber: aws.Int32(int32(i + 1)),
			CopySource: aws.String("images/src.bin"), CopySourceRange: aws.String(rng)})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: out.CopyPartResult.ETag})
	}
	if _, err := h.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: b, Key: k, UploadId: cr.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		t.Fatal(err)
	}
	g, err := h.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: b, Key: k})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(g.Body)
	if !bytes.Equal(got, src) || aws.ToString(g.ETag) != `"`+multipartETag(src[:6*mib], src[6*mib:])+`"` {
		t.Fatalf("copied %d bytes, etag %s", len(got), aws.ToString(g.ETag))
	}
}

func TestMultipartOutgrowsHot(t *testing.T) {
	h := newHarness(t, opts{hotQuota: "12MiB", coldQuota: "100MiB", extra: "multipart: {reserve: 1MiB}\n"})
	ctx := context.Background()
	data := randBytes(20 * mib)
	up := manager.NewUploader(h.s3, func(u *manager.Uploader) { u.PartSize = 5 * mib; u.Concurrency = 3 })
	_, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("huge.bin"), Body: bytes.NewReader(data)})
	if err == nil {
		t.Fatal("upload that cannot fit on r2 succeeded there")
	}
	h.runJobs() // the uploader aborted; release its parts
	if got := h.used("r2"); got != 0 {
		t.Fatalf("r2 used after abort %d", got)
	}
	// The retry is placed on a cold backend instead of failing again.
	if _, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("huge.bin"), Body: bytes.NewReader(data)}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(h.backendKeys("r2")) != 0 || len(h.backendKeys("oci-a"))+len(h.backendKeys("oci-b")) != 1 {
		t.Fatalf("placement r2=%v oci-a=%v oci-b=%v", h.backendKeys("r2"), h.backendKeys("oci-a"), h.backendKeys("oci-b"))
	}
	if h.get("huge.bin") != string(data) {
		t.Fatal("content mismatch")
	}
}

func TestStaleMultipartExpires(t *testing.T) {
	h := newHarness(t, opts{extra: "multipart: {reserve: 1MiB, ttl: 1ms}\n"})
	ctx := context.Background()
	cr, err := h.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String("forgotten")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("images"), Key: aws.String("forgotten"), UploadId: cr.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("abc")}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	res, err := h.app.Jobs.RunOnce(ctx)
	if err != nil || res.Expired != 1 {
		t.Fatalf("expire pass %+v %v", res, err)
	}
	if got := h.used("r2"); got != 0 {
		t.Fatalf("used %d", got)
	}
	if lu, _ := h.s3.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("images")}); len(lu.Uploads) != 0 {
		t.Fatalf("uploads left %v", lu.Uploads)
	}
}

// sizeHint is the metadata that announces a multipart upload's total size
// (aws s3 cp --metadata krems3-size=N).
func sizeHint(n int64) map[string]string {
	return map[string]string{"krems3-size": strconv.FormatInt(n, 10)}
}

func (h *harness) createUpload(key string, meta map[string]string) (string, error) {
	h.t.Helper()
	out, err := h.s3.CreateMultipartUpload(context.Background(), &s3.CreateMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String(key), Metadata: meta})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.UploadId), nil
}

func (h *harness) uploadPart(key, id string, n int32, data []byte) (string, error) {
	h.t.Helper()
	out, err := h.s3.UploadPart(context.Background(), &s3.UploadPartInput{Bucket: aws.String("images"), Key: aws.String(key), UploadId: aws.String(id),
		PartNumber: aws.Int32(n), Body: bytes.NewReader(data)})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.ETag), nil
}

func (h *harness) mustPart(key, id string, n int32, data []byte) types.CompletedPart {
	h.t.Helper()
	etag, err := h.uploadPart(key, id, n, data)
	if err != nil {
		h.t.Fatalf("part %d of %s: %v", n, key, err)
	}
	return types.CompletedPart{PartNumber: aws.Int32(n), ETag: aws.String(etag)}
}

func (h *harness) completeUpload(key, id string, size *int64, parts ...types.CompletedPart) error {
	h.t.Helper()
	_, err := h.s3.CompleteMultipartUpload(context.Background(), &s3.CompleteMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String(key), UploadId: aws.String(id),
		MpuObjectSize: size, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	return err
}

func (h *harness) abortUpload(key, id string) {
	h.t.Helper()
	if _, err := h.s3.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{Bucket: aws.String("images"), Key: aws.String(key), UploadId: aws.String(id)}); err != nil {
		h.t.Fatal(err)
	}
}

// reserved returns what is left of an upload's own reservation.
func (h *harness) reserved(id string) int64 {
	h.t.Helper()
	u, err := h.app.Store.UploadByID(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return u.ReservedBytes
}

func (h *harness) wantUsed(what, backend string, want int64) {
	h.t.Helper()
	if got := h.used(backend); got != want {
		h.t.Fatalf("%s: %s used %d (%.2f MiB), want %d (%.2f MiB)", what, backend, got, float64(got)/mib, want, float64(want)/mib)
	}
}

func TestMultipartSizeHintPlacement(t *testing.T) {
	// No backend has multipart.reserve (1GiB by default) free.
	for _, h := range harnesses(t, opts{hotQuota: "50MiB", coldQuota: "40MiB"}) {
		ctx := context.Background()
		if _, err := h.createUpload("plain.bin", nil); apiCode(err) != "InsufficientStorage" {
			t.Fatalf("no hint: %v", err)
		}

		// The SDK uploader passes the hint on; every part comes out of the
		// reservation, which the upload uses up exactly.
		data := randBytes(12 * mib)
		up := manager.NewUploader(h.s3, func(u *manager.Uploader) { u.PartSize = 5 * mib; u.Concurrency = 3 })
		if _, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("hinted.bin"), Body: bytes.NewReader(data),
			Metadata: sizeHint(int64(len(data)))}); err != nil {
			t.Fatalf("hinted upload: %v", err)
		}
		if h.get("hinted.bin") != string(data) || len(h.backendKeys("r2")) != 1 {
			t.Fatalf("hinted upload not on r2: %v", h.backendKeys("r2"))
		}
		h.wantUsed("after the uploader", "r2", 12*mib)

		// Reserved when the upload starts: 30MiB fits on r2, then 35MiB only
		// on a cold backend, and 45MiB nowhere.
		a, err := h.createUpload("a.bin", sizeHint(30*mib))
		if err != nil {
			t.Fatal(err)
		}
		h.wantUsed("30MiB announced", "r2", 42*mib)
		b, err := h.createUpload("b.bin", sizeHint(35*mib))
		if err != nil {
			t.Fatal(err)
		}
		ub, _ := h.app.Store.UploadByID(ctx, b)
		if ub.Backend == "r2" || ub.HintBytes != 35*mib || ub.ReservedBytes != 35*mib {
			t.Fatalf("35MiB upload %+v", ub)
		}
		h.wantUsed("35MiB announced", ub.Backend, 35*mib)
		if _, err := h.createUpload("c.bin", sizeHint(45*mib)); apiCode(err) != "InsufficientStorage" {
			t.Fatalf("45MiB announced: %v", err)
		}

		h.abortUpload("a.bin", a)
		h.abortUpload("b.bin", b)
		h.runJobs()
		h.wantUsed("after aborts", "r2", 12*mib)
		h.wantUsed("after aborts", ub.Backend, 0)
	}
}

func TestMultipartSizeHintParts(t *testing.T) {
	for _, h := range harnesses(t, opts{hotQuota: "20MiB"}) {
		ctx := context.Background()
		id, err := h.createUpload("a.bin", sizeHint(12*mib))
		if err != nil {
			t.Fatal(err)
		}
		h.wantUsed("created", "r2", 12*mib)
		p1, p2, p2b, p3 := randBytes(5*mib), randBytes(5*mib), randBytes(5*mib), randBytes(1*mib)
		c1 := h.mustPart("a.bin", id, 1, p1)
		h.mustPart("a.bin", id, 2, p2)
		h.wantUsed("parts within the hint", "r2", 12*mib)
		// Part 2 again: 2MiB were left, 3MiB more come from free space, and
		// the part it replaces gives its 5MiB back to the reservation.
		c2 := h.mustPart("a.bin", id, 2, p2b)
		h.wantUsed("part 2 replaced", "r2", 15*mib)
		if got := h.reserved(id); got != 5*mib {
			t.Fatalf("reservation after replacing part 2: %d", got)
		}
		c3 := h.mustPart("a.bin", id, 3, p3)
		h.wantUsed("part 3", "r2", 15*mib)
		lu, err := h.app.Store.ListUploads(ctx, "images", "", "", "", 10)
		if err != nil || len(lu) != 1 || lu[0].HintBytes != 12*mib || lu[0].ReservedBytes != 4*mib {
			t.Fatalf("list uploads %+v %v", lu, err)
		}
		// Completing releases the 4MiB nobody used.
		if err := h.completeUpload("a.bin", id, nil, c1, c2, c3); err != nil {
			t.Fatal(err)
		}
		if got := h.get("a.bin"); got != string(p1)+string(p2b)+string(p3) {
			t.Fatal("content mismatch")
		}
		h.wantUsed("completed", "r2", 11*mib)

		// Outgrowing the hint: the rest of a part has to fit in free space.
		id, err = h.createUpload("b.bin", sizeHint(6*mib))
		if err != nil {
			t.Fatal(err)
		}
		c1 = h.mustPart("b.bin", id, 1, randBytes(5*mib))
		h.wantUsed("second upload", "r2", 17*mib)
		if _, err := h.uploadPart("b.bin", id, 2, randBytes(8*mib)); apiCode(err) != "InsufficientStorage" {
			t.Fatalf("part past the hint and the quota: %v", err)
		}
		h.wantUsed("refused part", "r2", 17*mib)
		last := randBytes(3 * mib)
		c2 = h.mustPart("b.bin", id, 2, last)
		h.wantUsed("part past the hint", "r2", 19*mib)
		if err := h.completeUpload("b.bin", id, nil, c1, c2); err != nil {
			t.Fatal(err)
		}
		h.wantUsed("second upload completed", "r2", 19*mib)
		// As without a hint, a retry of the key avoids the backend it outgrew.
		id, err = h.createUpload("b.bin", sizeHint(1*mib))
		if err != nil {
			t.Fatal(err)
		}
		if u, _ := h.app.Store.UploadByID(ctx, id); u.Backend == "r2" {
			t.Fatal("retry placed on the backend the key outgrew")
		}
		h.abortUpload("b.bin", id)
		h.runJobs()
	}
}

func TestMultipartSizeHintAbort(t *testing.T) {
	for _, h := range harnesses(t, opts{extra: "jobs: {intent_ttl: 1ms}\n"}) {
		ctx := context.Background()
		id, err := h.createUpload("a.bin", sizeHint(16*mib))
		if err != nil {
			t.Fatal(err)
		}
		h.mustPart("a.bin", id, 1, randBytes(5*mib))
		// The stale-intent sweep leaves a live upload's reservation alone.
		time.Sleep(5 * time.Millisecond)
		res, err := h.app.Jobs.RunOnce(ctx)
		if err != nil || res.Reclaimed != 0 {
			t.Fatalf("sweep %+v %v", res, err)
		}
		h.wantUsed("after the sweep", "r2", 16*mib)
		if got := h.reserved(id); got != 11*mib {
			t.Fatalf("reservation after the sweep: %d", got)
		}
		h.mustPart("a.bin", id, 2, randBytes(5*mib))
		h.wantUsed("part after the sweep", "r2", 16*mib)

		// Abort: the unused 6MiB go at once, the parts once the backend has
		// discarded them.
		h.abortUpload("a.bin", id)
		h.wantUsed("aborting", "r2", 10*mib)
		h.runJobs()
		h.wantUsed("aborted", "r2", 0)
	}

	// Uploads nobody finishes are aborted after multipart.ttl, reservation and all.
	for _, h := range harnesses(t, opts{extra: "multipart: {ttl: 1ms}\n"}) {
		ctx := context.Background()
		id, err := h.createUpload("forgotten", sizeHint(8*mib))
		if err != nil {
			t.Fatal(err)
		}
		h.mustPart("forgotten", id, 1, []byte("abc"))
		h.wantUsed("created", "r2", 8*mib)
		time.Sleep(5 * time.Millisecond)
		res, err := h.app.Jobs.RunOnce(ctx)
		if err != nil || res.Expired != 1 {
			t.Fatalf("expire pass %+v %v", res, err)
		}
		h.wantUsed("expired", "r2", 0)
	}
}

func TestMultipartSizeHintHeader(t *testing.T) {
	for _, h := range harnesses(t, opts{}) {
		ctx := context.Background()
		for _, v := range []string{"abc", "-1", "1.5", "1e6", "0x10", "5497558138881"} {
			if _, err := h.createUpload("bad.bin", map[string]string{"krems3-size": v}); apiCode(err) != "InvalidArgument" {
				t.Errorf("hint %q: %v", v, err)
			}
		}
		// 5TiB is a valid hint, just not one that fits here.
		if _, err := h.createUpload("big.bin", sizeHint(5<<40)); apiCode(err) != "InsufficientStorage" {
			t.Errorf("5TiB hint: %v", err)
		}
		if lu, _ := h.app.Store.ListUploads(ctx, "images", "", "", "", 10); len(lu) != 0 {
			t.Fatalf("refused uploads were recorded: %+v", lu)
		}
		h.wantUsed("refused", "r2", 0)

		// The hint is krems3's: neither the object nor the backend keeps it.
		meta := sizeHint(6 * mib)
		meta["owner"] = "yj"
		id, err := h.createUpload("kept.bin", meta)
		if err != nil {
			t.Fatal(err)
		}
		if u, _ := h.app.Store.UploadByID(ctx, id); u.Meta["x-amz-meta-owner"] != "yj" || len(u.Meta) != 1 {
			t.Fatalf("upload meta %v", u.Meta)
		}
		c1 := h.mustPart("kept.bin", id, 1, randBytes(6*mib))
		if err := h.completeUpload("kept.bin", id, nil, c1); err != nil {
			t.Fatal(err)
		}
		hd, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("kept.bin")})
		if err != nil || len(hd.Metadata) != 1 || hd.Metadata["owner"] != "yj" {
			t.Fatalf("head metadata %v %v", hd.Metadata, err)
		}
		// Nor does a plain PUT (aws s3 cp sends the same metadata for small files).
		if _, err := h.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("images"), Key: aws.String("small.txt"), Body: strings.NewReader("hi"), Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		hd, err = h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String("small.txt")})
		if err != nil || len(hd.Metadata) != 1 || hd.Metadata["owner"] != "yj" {
			t.Fatalf("put metadata %v %v", hd.Metadata, err)
		}
		for _, k := range h.backendKeys("r2") {
			obj, err := h.fakes["r2"].HeadObject("store", k)
			if err != nil {
				t.Fatal(err)
			}
			for name := range obj.Metadata {
				if strings.Contains(strings.ToLower(name), "krems3-size") {
					t.Fatalf("backend copy %s carries %s", k, name)
				}
			}
			if obj.Metadata["X-Amz-Meta-Owner"] != "yj" {
				t.Fatalf("backend copy %s lost its metadata: %v", k, obj.Metadata)
			}
		}
	}
}

func TestCompleteMultipartObjectSize(t *testing.T) {
	for _, h := range harnesses(t, opts{extra: "multipart: {reserve: 1MiB}\n"}) {
		ctx := context.Background()
		for _, hint := range []map[string]string{nil, sizeHint(6 * mib)} {
			key := "sized.bin"
			id, err := h.createUpload(key, hint)
			if err != nil {
				t.Fatal(err)
			}
			p1, p2 := randBytes(5*mib), randBytes(1*mib)
			c1, c2 := h.mustPart(key, id, 1, p1), h.mustPart(key, id, 2, p2)
			used := h.used("r2")
			if err := h.completeUpload(key, id, aws.Int64(6*mib+1), c1, c2); apiCode(err) != "InvalidRequest" {
				t.Fatalf("hint %v, wrong x-amz-mp-object-size: %v", hint, err)
			}
			// Nothing was committed: the upload is still there to finish.
			if _, err := h.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("images"), Key: aws.String(key)}); err == nil {
				t.Fatal("object committed despite the size mismatch")
			}
			h.wantUsed("size mismatch", "r2", used)
			if err := h.completeUpload(key, id, aws.Int64(6*mib), c1, c2); err != nil {
				t.Fatal(err)
			}
			if h.get(key) != string(p1)+string(p2) {
				t.Fatal("content mismatch")
			}
			if _, err := h.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("images"), Key: aws.String(key)}); err != nil {
				t.Fatal(err)
			}
			h.runJobs()
			h.wantUsed("deleted", "r2", 0)
		}
	}
}

func TestMultipartSizeHintConcurrentParts(t *testing.T) {
	for _, h := range harnesses(t, opts{}) {
		id, err := h.createUpload("a.bin", sizeHint(10*mib))
		if err != nil {
			t.Fatal(err)
		}
		// Part 1 sent four times at once (a client retrying), part 2 once.
		p1, p2 := randBytes(5*mib), randBytes(5*mib)
		errs := make(chan error, 5)
		for i := 0; i < 5; i++ {
			go func() {
				n, data := int32(1), p1
				if i == 4 {
					n, data = 2, p2
				}
				_, err := h.uploadPart("a.bin", id, n, data)
				errs <- err
			}()
		}
		for i := 0; i < 5; i++ {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if r := h.reserved(id); r < 0 || r > 10*mib || h.used("r2") != 10*mib+r {
			t.Fatalf("used %d with %d reserved", h.used("r2"), r)
		}
		lp, err := h.s3.ListParts(context.Background(), &s3.ListPartsInput{Bucket: aws.String("images"), Key: aws.String("a.bin"), UploadId: aws.String(id)})
		if err != nil || len(lp.Parts) != 2 {
			t.Fatalf("parts %+v %v", lp, err)
		}
		if err := h.completeUpload("a.bin", id, aws.Int64(10*mib),
			types.CompletedPart{PartNumber: aws.Int32(1), ETag: lp.Parts[0].ETag}, types.CompletedPart{PartNumber: aws.Int32(2), ETag: lp.Parts[1].ETag}); err != nil {
			t.Fatal(err)
		}
		if h.get("a.bin") != string(p1)+string(p2) {
			t.Fatal("content mismatch")
		}
		h.wantUsed("completed", "r2", 10*mib)
	}
}
