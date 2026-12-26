package gateway

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/youngjun-99/krems3/internal/backend"
	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/pathfmt"
	"github.com/youngjun-99/krems3/internal/sigv4"
	"github.com/youngjun-99/krems3/internal/store"
)

const (
	minPartSize   = 5 << 20
	maxPartNumber = 10000
	maxPartSize   = 5 << 30
)

var (
	errNoSuchUpload = errorf(404, "NoSuchUpload", "The specified multipart upload does not exist. The upload ID might be invalid, or the multipart upload might have been aborted or completed.")
	errInvalidPart  = errorf(400, "InvalidPart", "One or more of the specified parts could not be found. The part might not have been uploaded, or the specified entity tag might not have matched the part's entity tag.")
	errPartOrder    = errorf(400, "InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.")
	errTooSmall     = errorf(400, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size.")
)

// mpuFailure remembers that a multipart upload of a key ran out of room on
// a backend, so the client's retry of that key is placed elsewhere. S3 never
// announces the upload's total size (only krems3's optional size hint does),
// and parts arrive concurrently, so guessing how much room the retry needs
// would undershoot.
type mpuFailure struct {
	backends map[string]time.Time // backend -> until
}

const mpuFailureTTL = time.Hour

func (s *Server) noteMultipartFull(u *store.Upload) {
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, f := range s.mpuFail { // prune
		for b, until := range f.backends {
			if now.After(until) {
				delete(f.backends, b)
			}
		}
		if len(f.backends) == 0 {
			delete(s.mpuFail, k)
		}
	}
	k := u.Bucket + "/" + u.Key
	f, ok := s.mpuFail[k]
	if !ok {
		f = mpuFailure{backends: map[string]time.Time{}}
		s.mpuFail[k] = f
	}
	f.backends[u.Backend] = now.Add(mpuFailureTTL)
}

// multipartSkips reports whether a new upload of bucket/key should avoid
// backend because an earlier one outgrew it.
func (s *Server) multipartSkips(bucket, key, backend string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.mpuFail[bucket+"/"+key].backends[backend]
	return ok && s.Now().Before(until)
}

func (s *Server) createMultipart(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) error {
	if len(key) > pathfmt.MaxKeyLen(bucket) {
		return errKeyTooLong
	}
	ctype, meta, err := metaFromHeaders(r.Header)
	if err != nil {
		return err
	}
	// Without a size hint the upload could grow to anything, so it only goes
	// where multipart.reserve is free. With one, exactly that much is
	// reserved up front for its parts.
	hint, hinted, err := sizeHint(r.Header)
	if err != nil {
		return err
	}
	need := int64(s.cfg.Multipart.Reserve)
	if hinted {
		need = hint
	}
	candidates, used, err := s.placement(ctx)
	if err != nil {
		return err
	}
	exhausted := false
	for _, b := range candidates {
		name := b.Config.Name
		if int64(b.Config.QuotaBytes)-used[name] < need || s.multipartSkips(bucket, key, name) {
			continue
		}
		id := uuid.Must(uuid.NewV7())
		path := pathfmt.Build(bucket, key, id)
		// The reservation is an intent under the upload's ID until
		// CreateUpload moves it onto the upload, so a crash in between
		// leaves nothing the stale-intent sweep cannot reclaim.
		reserved := hint > 0
		if reserved {
			err := s.st.Reserve(ctx, id.String(), name, int64(b.Config.QuotaBytes), hint, path, store.IntentUpload)
			if errors.Is(err, store.ErrNoSpace) {
				continue // taken by someone else since placement looked
			}
			if err != nil {
				return err
			}
		}
		unreserve := func() {
			if reserved {
				s.st.CancelIntent(context.WithoutCancel(ctx), id.String())
			}
		}
		if err := s.budget.Charge(name, "CreateMultipartUpload", true); err != nil {
			exhausted = true
			unreserve()
			continue
		}
		backendID, err := b.Client.CreateMultipart(ctx, path, BackendHeaders(ctype, meta))
		if err != nil {
			unreserve()
			return err
		}
		u := &store.Upload{
			ID: id.String(), Bucket: bucket, Key: key, Backend: name, Path: path, BackendUploadID: backendID,
			ContentType: ctype, Meta: meta, CreatedAt: s.Now().UnixMilli(), HintBytes: hint,
		}
		if err := s.st.CreateUpload(context.WithoutCancel(ctx), u); err != nil {
			b.Client.AbortMultipart(context.WithoutCancel(ctx), path, backendID)
			unreserve()
			return err
		}
		writeXML(w, 200, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			Xmlns    string   `xml:"xmlns,attr"`
			Bucket   string   `xml:"Bucket"`
			Key      string   `xml:"Key"`
			UploadID string   `xml:"UploadId"`
		}{Xmlns: xmlns, Bucket: bucket, Key: key, UploadID: u.ID})
		return nil
	}
	if exhausted {
		return errSlowDown
	}
	return errNoStorage
}

func (s *Server) upload(ctx context.Context, q url.Values, bucket, key string) (*store.Upload, error) {
	u, err := s.st.GetUpload(ctx, q.Get("uploadId"), bucket, key)
	if errors.Is(err, store.ErrNoSuchUpload) {
		return nil, errNoSuchUpload
	}
	return u, err
}

func partNumber(q url.Values) (int, error) {
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > maxPartNumber {
		return 0, errorf(400, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
	}
	return n, nil
}

// sendPart reserves room for a part on the upload's backend (out of the
// upload's own reservation first, if it announced its size) and streams it
// there, recording it under number n.
func (s *Server) sendPart(ctx context.Context, u *store.Upload, n int, body io.Reader, size int64, md5Hex func() string, bodyErr func() error) error {
	b := s.fleet.Get(u.Backend)
	if b == nil {
		return errInternal
	}
	intent := uuid.Must(uuid.NewV7()).String()
	if err := s.st.ReservePart(ctx, intent, u, int64(b.Config.QuotaBytes), size); err != nil {
		if errors.Is(err, store.ErrNoSpace) {
			s.noteMultipartFull(u)
			return errNoStorage
		}
		return err
	}
	if err := s.budget.Charge(u.Backend, "UploadPart", true); err != nil {
		s.st.CancelIntent(context.WithoutCancel(ctx), intent)
		return errSlowDown
	}
	if size == 0 {
		body = nil
	}
	etag, err := b.Client.UploadPart(ctx, u.Path, u.BackendUploadID, n, body, size)
	if err != nil {
		// A part the backend may have kept is discarded on complete or
		// abort, so the reservation can go back now.
		s.st.CancelIntent(context.WithoutCancel(ctx), intent)
		if berr := bodyErr(); berr != nil {
			return berr
		}
		return err
	}
	s.budget.AddBytes(u.Backend, budget.MetricIngress, size)
	err = s.st.PutPart(context.WithoutCancel(ctx), intent, u.ID, store.Part{
		Number: n, Size: size, ETag: md5Hex(), BackendETag: etag, UpdatedAt: s.Now().UnixMilli(),
	})
	if errors.Is(err, store.ErrNoSuchUpload) {
		return errNoSuchUpload
	}
	return err
}

func (s *Server) uploadPart(ctx context.Context, w http.ResponseWriter, r *http.Request, auth *sigv4.Auth, q url.Values, bucket, key string) error {
	n, err := partNumber(q)
	if err != nil {
		return err
	}
	u, err := s.upload(ctx, q, bucket, key)
	if err != nil {
		return err
	}
	up, err := newUpload(r, auth)
	if err != nil {
		return err
	}
	if up.size > maxPartSize {
		return errTooLarge
	}
	if up.size == 0 {
		if err := up.drainEmpty(); err != nil {
			return err
		}
	}
	if err := s.sendPart(ctx, u, n, up.body, up.size, up.etag, func() error { return up.body.err }); err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+up.etag()+`"`)
	w.WriteHeader(200)
	return nil
}

// parseCopyRange reads x-amz-copy-source-range ("bytes=first-last").
func parseCopyRange(v string, size int64) (first, length int64, err error) {
	if v == "" {
		return 0, size, nil
	}
	bad := errorf(400, "InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
	spec, ok := strings.CutPrefix(v, "bytes=")
	if !ok {
		return 0, 0, bad
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, bad
	}
	first, err1 := strconv.ParseInt(a, 10, 64)
	last, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || first < 0 || last < first {
		return 0, 0, bad
	}
	if last >= size {
		return 0, 0, errorf(400, "InvalidRange", "The requested range is not satisfiable")
	}
	return first, last - first + 1, nil
}

func (s *Server) uploadPartCopy(ctx context.Context, w http.ResponseWriter, r *http.Request, q url.Values, bucket, key string) error {
	n, err := partNumber(q)
	if err != nil {
		return err
	}
	u, err := s.upload(ctx, q, bucket, key)
	if err != nil {
		return err
	}
	src, err := s.copySource(ctx, r)
	if err != nil {
		return err
	}
	first, length, err := parseCopyRange(r.Header.Get("X-Amz-Copy-Source-Range"), src.Size)
	if err != nil {
		return err
	}
	if length > maxPartSize {
		return errTooLarge
	}
	srcB := s.fleet.Get(src.Backend)
	if srcB == nil {
		return errInternal
	}
	// The part is streamed through krems3 rather than copied server-side, so
	// krems3 knows its MD5 and can show the client the ETag S3 would.
	if err := s.budget.Charge(src.Backend, "GetObject", true); err != nil {
		return errSlowDown
	}
	h := md5.New()
	var body io.Reader
	var resp *http.Response
	if length > 0 {
		rng := "bytes=" + strconv.FormatInt(first, 10) + "-" + strconv.FormatInt(first+length-1, 10)
		if resp, err = srcB.Client.Get(ctx, src.Path, rng); err != nil {
			return err
		}
		defer resp.Body.Close()
		body = io.TeeReader(io.LimitReader(resp.Body, length), h)
	}
	md5Hex := func() string { return hex.EncodeToString(h.Sum(nil)) }
	if err := s.sendPart(ctx, u, n, body, length, md5Hex, func() error { return nil }); err != nil {
		return err
	}
	s.budget.AddBytes(src.Backend, budget.MetricEgress, length)
	writeXML(w, 200, struct {
		XMLName      xml.Name `xml:"CopyPartResult"`
		Xmlns        string   `xml:"xmlns,attr"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
	}{Xmlns: xmlns, LastModified: s3Time(s.Now().UnixMilli()), ETag: `"` + md5Hex() + `"`})
	return nil
}

func (s *Server) completeMultipart(ctx context.Context, w http.ResponseWriter, r *http.Request, q url.Values, bucket, key string) error {
	u, err := s.upload(ctx, q, bucket, key)
	if err != nil {
		return err
	}
	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		return errMalformedXML
	}
	if len(req.Parts) == 0 {
		return errorf(400, "InvalidRequest", "You must specify at least one part")
	}
	stored, err := s.st.Parts(ctx, u.ID, 0, maxPartNumber)
	if err != nil {
		return err
	}
	byNum := map[int]store.Part{}
	for _, p := range stored {
		byNum[p.Number] = p
	}

	// Order and identity first, then sizes, as S3 reports them.
	prev := 0
	for _, rp := range req.Parts {
		if rp.PartNumber <= prev {
			return errPartOrder
		}
		prev = rp.PartNumber
		if p, ok := byNum[rp.PartNumber]; !ok || strings.Trim(rp.ETag, `" `) != p.ETag {
			return errInvalidPart
		}
	}
	var completed []backend.CompletedPart
	var listed []int
	var size int64
	sum := md5.New()
	for i, rp := range req.Parts {
		p := byNum[rp.PartNumber]
		if i < len(req.Parts)-1 && p.Size < minPartSize {
			return errTooSmall
		}
		raw, _ := hex.DecodeString(p.ETag)
		sum.Write(raw)
		size += p.Size
		listed = append(listed, p.Number)
		completed = append(completed, backend.CompletedPart{Number: p.Number, ETag: p.BackendETag})
	}
	if v := r.Header.Get("X-Amz-Mp-Object-Size"); v != "" {
		want, err := strconv.ParseInt(v, 10, 64)
		if err != nil || want < 0 {
			return errorf(400, "InvalidArgument", "The x-amz-mp-object-size header must be a non-negative integer.")
		}
		if want != size {
			return errorf(400, "InvalidRequest", "The provided x-amz-mp-object-size header value "+v+" does not match the total size of the listed parts, "+strconv.FormatInt(size, 10)+" bytes.")
		}
	}

	if err := s.budget.Charge(u.Backend, "CompleteMultipartUpload", true); err != nil {
		return errSlowDown
	}
	b := s.fleet.Get(u.Backend)
	if b == nil {
		return errInternal
	}
	if err := b.Client.CompleteMultipart(ctx, u.Path, u.BackendUploadID, completed); err != nil {
		return err
	}

	now := s.Now().UnixMilli()
	obj := &store.Object{
		Bucket: bucket, Key: key, Backend: u.Backend, Path: u.Path, Size: size,
		ETag:        hex.EncodeToString(sum.Sum(nil)) + "-" + strconv.Itoa(len(listed)),
		ContentType: u.ContentType, Meta: u.Meta, CreatedAt: now, UpdatedAt: now,
	}
	replaced, err := s.st.CompleteUpload(context.WithoutCancel(ctx), u.ID, listed, obj)
	if err != nil {
		if errors.Is(err, store.ErrNoSuchUpload) {
			// Aborted while the backend was assembling it: the object exists
			// there but nothing points at it.
			s.st.EnqueueOrphan(context.WithoutCancel(ctx), u.Backend, u.Path, size)
			s.wakeJobs()
			return errNoSuchUpload
		}
		return err
	}
	if replaced != nil {
		s.wakeJobs()
	}
	writeXML(w, 200, struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}{Xmlns: xmlns, Location: "/" + bucket + "/" + sigv4.URIEncode(key, false), Bucket: bucket, Key: key, ETag: `"` + obj.ETag + `"`})
	return nil
}

func (s *Server) abortMultipart(ctx context.Context, w http.ResponseWriter, q url.Values, bucket, key string) error {
	u, err := s.upload(ctx, q, bucket, key)
	if err != nil {
		return err
	}
	if err := s.st.AbortUpload(context.WithoutCancel(ctx), u.ID); err != nil {
		return err
	}
	s.wakeJobs()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listParts(ctx context.Context, w http.ResponseWriter, q url.Values, bucket, key string) error {
	u, err := s.upload(ctx, q, bucket, key)
	if err != nil {
		return err
	}
	maxParts := 1000
	if v := q.Get("max-parts"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < maxParts {
			maxParts = n
		}
	}
	marker, _ := strconv.Atoi(q.Get("part-number-marker"))
	parts, err := s.st.Parts(ctx, u.ID, marker, maxParts+1)
	if err != nil {
		return err
	}
	truncated := len(parts) > maxParts
	if truncated {
		parts = parts[:maxParts]
	}
	type part struct {
		PartNumber   int    `xml:"PartNumber"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	out := struct {
		XMLName              xml.Name `xml:"ListPartsResult"`
		Xmlns                string   `xml:"xmlns,attr"`
		Bucket               string   `xml:"Bucket"`
		Key                  string   `xml:"Key"`
		UploadID             string   `xml:"UploadId"`
		Initiator            *owner   `xml:"Initiator"`
		Owner                *owner   `xml:"Owner"`
		StorageClass         string   `xml:"StorageClass"`
		PartNumberMarker     int      `xml:"PartNumberMarker"`
		NextPartNumberMarker int      `xml:"NextPartNumberMarker"`
		MaxParts             int      `xml:"MaxParts"`
		IsTruncated          bool     `xml:"IsTruncated"`
		Parts                []part   `xml:"Part"`
	}{Xmlns: xmlns, Bucket: bucket, Key: key, UploadID: u.ID, Initiator: krems3Owner, Owner: krems3Owner,
		StorageClass: "STANDARD", PartNumberMarker: marker, MaxParts: maxParts, IsTruncated: truncated}
	for _, p := range parts {
		out.Parts = append(out.Parts, part{p.Number, s3Time(p.UpdatedAt), `"` + p.ETag + `"`, p.Size})
		out.NextPartNumberMarker = p.Number
	}
	writeXML(w, 200, out)
	return nil
}

func (s *Server) listUploads(ctx context.Context, w http.ResponseWriter, q url.Values, bucket string) error {
	maxUploads := 1000
	if v := q.Get("max-uploads"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < maxUploads {
			maxUploads = n
		}
	}
	prefix, keyMarker, idMarker := q.Get("prefix"), q.Get("key-marker"), q.Get("upload-id-marker")
	ups, err := s.st.ListUploads(ctx, bucket, prefix, keyMarker, idMarker, maxUploads+1)
	if err != nil {
		return err
	}
	truncated := len(ups) > maxUploads
	if truncated {
		ups = ups[:maxUploads]
	}
	enc := q.Get("encoding-type") == "url"
	encode := func(v string) string {
		if !enc {
			return v
		}
		return strings.ReplaceAll(url.QueryEscape(v), "%2F", "/")
	}
	type upload struct {
		Key          string `xml:"Key"`
		UploadID     string `xml:"UploadId"`
		Initiator    *owner `xml:"Initiator"`
		Owner        *owner `xml:"Owner"`
		StorageClass string `xml:"StorageClass"`
		Initiated    string `xml:"Initiated"`
	}
	out := struct {
		XMLName            xml.Name `xml:"ListMultipartUploadsResult"`
		Xmlns              string   `xml:"xmlns,attr"`
		Bucket             string   `xml:"Bucket"`
		KeyMarker          string   `xml:"KeyMarker"`
		UploadIDMarker     string   `xml:"UploadIdMarker"`
		NextKeyMarker      string   `xml:"NextKeyMarker,omitempty"`
		NextUploadIDMarker string   `xml:"NextUploadIdMarker,omitempty"`
		Prefix             string   `xml:"Prefix"`
		EncodingType       string   `xml:"EncodingType,omitempty"`
		MaxUploads         int      `xml:"MaxUploads"`
		IsTruncated        bool     `xml:"IsTruncated"`
		Uploads            []upload `xml:"Upload"`
	}{Xmlns: xmlns, Bucket: bucket, KeyMarker: encode(keyMarker), UploadIDMarker: idMarker, Prefix: encode(prefix),
		MaxUploads: maxUploads, IsTruncated: truncated}
	if enc {
		out.EncodingType = "url"
	}
	for _, u := range ups {
		out.Uploads = append(out.Uploads, upload{encode(u.Key), u.ID, krems3Owner, krems3Owner, "STANDARD", s3Time(u.CreatedAt)})
	}
	if truncated && len(ups) > 0 {
		last := ups[len(ups)-1]
		out.NextKeyMarker, out.NextUploadIDMarker = encode(last.Key), last.ID
	}
	writeXML(w, 200, out)
	return nil
}
