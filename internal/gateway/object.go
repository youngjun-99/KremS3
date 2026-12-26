package gateway

import (
	"context"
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

// claim is space reserved on one backend for one new copy.
type claim struct {
	b    *Backend
	id   string
	path string
}

// claimSpace walks the placement order and reserves size bytes on the first
// backend with both room and request allowance for op.
func (s *Server) claimSpace(ctx context.Context, bucket, key string, size int64, op string, only *Backend) (*claim, error) {
	candidates := []*Backend{only}
	if only == nil {
		var err error
		if candidates, _, err = s.placement(ctx); err != nil {
			return nil, err
		}
	}
	exhausted := false
	for _, b := range candidates {
		if b.Draining {
			continue
		}
		id := uuid.Must(uuid.NewV7())
		path := pathfmt.Build(bucket, key, id)
		err := s.st.Reserve(ctx, id.String(), b.Config.Name, int64(b.Config.QuotaBytes), size, path, "put")
		if errors.Is(err, store.ErrNoSpace) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := s.budget.Charge(b.Config.Name, op, true); err != nil {
			exhausted = true
			if cerr := s.st.CancelIntent(ctx, id.String()); cerr != nil {
				return nil, cerr
			}
			continue
		}
		return &claim{b: b, id: id.String(), path: path}, nil
	}
	if exhausted {
		return nil, errSlowDown
	}
	return nil, errNoStorage
}

// release gives a claim back after a failed upload. sentAll says whether the
// whole body went out, in which case the backend may hold the object even
// though no answer arrived, and the path has to be queued for deletion.
func (s *Server) release(ctx context.Context, c *claim, err error, sentAll bool) {
	var be *backend.Error
	answered := errors.As(err, &be)
	ctx = context.WithoutCancel(ctx)
	var rerr error
	if sentAll && !answered {
		rerr = s.st.AbandonIntent(ctx, c.id)
		s.wakeJobs()
	} else {
		rerr = s.st.CancelIntent(ctx, c.id)
	}
	if rerr != nil {
		s.log.Error("releasing reservation", "backend", c.b.Config.Name, "path", c.path, "err", rerr)
	}
}

func (s *Server) commit(ctx context.Context, c *claim, obj *store.Object) error {
	replaced, err := s.st.Commit(context.WithoutCancel(ctx), c.id, obj)
	if err != nil {
		return err
	}
	if replaced != nil {
		s.wakeJobs()
	}
	return nil
}

func (s *Server) putObject(ctx context.Context, w http.ResponseWriter, r *http.Request, auth *sigv4.Auth, bucket, key string) error {
	if len(key) > pathfmt.MaxKeyLen(bucket) {
		return errKeyTooLong
	}
	ctype, meta, err := metaFromHeaders(r.Header)
	if err != nil {
		return err
	}
	up, err := newUpload(r, auth)
	if err != nil {
		return err
	}
	if up.size == 0 {
		if err := up.drainEmpty(); err != nil {
			return err
		}
	}
	c, err := s.claimSpace(ctx, bucket, key, up.size, "PutObject", nil)
	if err != nil {
		return err
	}
	var body io.Reader = up.body
	if up.size == 0 {
		body = nil
	}
	if err := c.b.Client.Put(ctx, c.path, body, up.size, BackendHeaders(ctype, meta)); err != nil {
		s.release(ctx, c, err, up.body.released == up.size && up.size > 0)
		if up.body.err != nil {
			return up.body.err // the client's fault: bad digest, short body...
		}
		return err
	}
	s.budget.AddBytes(c.b.Config.Name, budget.MetricIngress, up.size)

	now := s.Now().UnixMilli()
	obj := &store.Object{
		Bucket: bucket, Key: key, Backend: c.b.Config.Name, Path: c.path, Size: up.size,
		ETag: up.etag(), SHA256: up.sha256Hex(), ContentType: ctype, Meta: meta,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.commit(ctx, c, obj); err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+obj.ETag+`"`)
	w.WriteHeader(200)
	return nil
}

// objectHeaders writes what GET and HEAD share. Presigned and signed
// requests may override some of them with response-* query parameters.
func objectHeaders(w http.ResponseWriter, o *store.Object, q url.Values) {
	h := w.Header()
	h.Set("Content-Type", o.ContentType)
	for k, v := range o.Meta {
		h.Set(k, v)
	}
	h.Set("ETag", `"`+o.ETag+`"`)
	h.Set("Last-Modified", time.UnixMilli(o.UpdatedAt).UTC().Format(http.TimeFormat))
	h.Set("Accept-Ranges", "bytes")
	for param, header := range map[string]string{
		"response-content-type":        "Content-Type",
		"response-content-language":    "Content-Language",
		"response-expires":             "Expires",
		"response-cache-control":       "Cache-Control",
		"response-content-disposition": "Content-Disposition",
		"response-content-encoding":    "Content-Encoding",
	} {
		if v := q.Get(param); v != "" {
			h.Set(header, v)
		}
	}
}

// preconditions evaluates If-* headers against o. It returns 304 or 412 when
// the request should stop there, and 0 to carry on.
func preconditions(r *http.Request, o *store.Object) int {
	etag := `"` + o.ETag + `"`
	mod := time.UnixMilli(o.UpdatedAt).UTC().Truncate(time.Second)
	match := func(header string) bool {
		for _, t := range strings.Split(header, ",") {
			t = strings.TrimSpace(t)
			if t == "*" || t == etag || t == o.ETag || strings.TrimPrefix(t, "W/") == etag {
				return true
			}
		}
		return false
	}
	if v := r.Header.Get("If-Match"); v != "" && !match(v) {
		return http.StatusPreconditionFailed
	}
	if v := r.Header.Get("If-Unmodified-Since"); v != "" && r.Header.Get("If-Match") == "" {
		if t, err := http.ParseTime(v); err == nil && mod.After(t) {
			return http.StatusPreconditionFailed
		}
	}
	if v := r.Header.Get("If-None-Match"); v != "" {
		if match(v) {
			return http.StatusNotModified
		}
	} else if v := r.Header.Get("If-Modified-Since"); v != "" {
		if t, err := http.ParseTime(v); err == nil && !mod.After(t) {
			return http.StatusNotModified
		}
	}
	return 0
}

func (s *Server) lookup(ctx context.Context, bucket, key string) (*store.Object, error) {
	o, err := s.st.Get(ctx, bucket, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoSuchKey
	}
	return o, err
}

func (s *Server) headObject(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) error {
	o, err := s.lookup(ctx, bucket, key)
	if err != nil {
		return err
	}
	// Answered from the database: a HEAD costs the backend nothing.
	if st := preconditions(r, o); st != 0 {
		w.WriteHeader(st)
		return nil
	}
	objectHeaders(w, o, nil)
	w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
	w.WriteHeader(200)
	return nil
}

func (s *Server) getObject(ctx context.Context, w http.ResponseWriter, r *http.Request, q url.Values, bucket, key string) error {
	o, err := s.lookup(ctx, bucket, key)
	if err != nil {
		return err
	}
	if st := preconditions(r, o); st != 0 {
		if st == http.StatusNotModified {
			w.Header().Set("ETag", `"`+o.ETag+`"`)
			w.WriteHeader(st)
			return nil
		}
		return errPrecondition
	}
	b := s.fleet.Get(o.Backend)
	if b == nil {
		s.log.Error("object on unconfigured backend", "bucket", bucket, "key", key, "backend", o.Backend)
		return errInternal
	}
	if err := s.budget.Charge(o.Backend, "GetObject", true); err != nil {
		return errSlowDown
	}
	resp, err := b.Client.Get(ctx, o.Path, r.Header.Get("Range"))
	if err != nil {
		if backend.IsStatus(err, http.StatusRequestedRangeNotSatisfiable) {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(o.Size, 10))
			return errInvalidRange
		}
		if backend.IsStatus(err, http.StatusNotFound) {
			s.log.Error("object bytes missing on backend", "bucket", bucket, "key", key, "backend", o.Backend, "path", o.Path)
		}
		return err
	}
	defer resp.Body.Close()
	s.noteRead(bucket, key)
	objectHeaders(w, o, q)
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(resp.StatusCode)
	n, err := io.Copy(w, resp.Body)
	s.budget.AddBytes(o.Backend, budget.MetricEgress, n)
	if err != nil && ctx.Err() == nil {
		s.log.Warn("GET stream interrupted", "bucket", bucket, "key", key, "backend", o.Backend, "sent", n, "err", err)
	}
	return nil
}

func (s *Server) deleteObject(ctx context.Context, w http.ResponseWriter, bucket, key string) error {
	removed, err := s.st.Delete(context.WithoutCancel(ctx), bucket, key)
	if err != nil {
		return err
	}
	if removed != nil {
		s.wakeJobs()
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) deleteObjects(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket string) error {
	var req struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil || len(req.Objects) == 0 || len(req.Objects) > 1000 {
		return errMalformedXML
	}
	type deleted struct {
		Key string `xml:"Key"`
	}
	type delError struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	var out struct {
		XMLName xml.Name   `xml:"DeleteResult"`
		Xmlns   string     `xml:"xmlns,attr"`
		Deleted []deleted  `xml:"Deleted"`
		Errors  []delError `xml:"Error"`
	}
	out.Xmlns = xmlns
	any := false
	for _, o := range req.Objects {
		removed, err := s.st.Delete(context.WithoutCancel(ctx), bucket, o.Key)
		if err != nil {
			out.Errors = append(out.Errors, delError{Key: o.Key, Code: "InternalError", Message: "delete failed"})
			s.log.Error("DeleteObjects", "bucket", bucket, "key", o.Key, "err", err)
			continue
		}
		any = any || removed != nil
		if !req.Quiet {
			out.Deleted = append(out.Deleted, deleted{Key: o.Key})
		}
	}
	if any {
		s.wakeJobs()
	}
	writeXML(w, 200, out)
	return nil
}

func (s *Server) copyObject(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) error {
	if len(key) > pathfmt.MaxKeyLen(bucket) {
		return errKeyTooLong
	}
	src, err := s.copySource(ctx, r)
	if err != nil {
		return err
	}
	srcBucket, srcKey := src.Bucket, src.Key
	if src.Size > MaxObjectSize {
		return errorf(400, "InvalidRequest", "The specified copy source is larger than the maximum allowable size for a copy source: 5368709120")
	}

	ctype, meta := src.ContentType, src.Meta
	if strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		if ctype, meta, err = metaFromHeaders(r.Header); err != nil {
			return err
		}
	} else if srcBucket == bucket && srcKey == key {
		return errorf(400, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}

	srcBackend := s.fleet.Get(src.Backend)
	if srcBackend == nil {
		return errInternal
	}
	// Prefer a server-side copy on the backend that already holds the bytes.
	c, err := s.claimSpace(ctx, bucket, key, src.Size, "CopyObject", srcBackend)
	if err == nil {
		if err := srcBackend.Client.Copy(ctx, src.Path, c.path, BackendHeaders(ctype, meta)); err != nil {
			s.release(ctx, c, err, true)
			return err
		}
	} else if errors.Is(err, errNoStorage) || errors.Is(err, errSlowDown) {
		// No room or allowance there: stream it to wherever placement says.
		if c, err = s.streamCopy(ctx, src, bucket, key, ctype, meta); err != nil {
			return err
		}
	} else {
		return err
	}

	now := s.Now().UnixMilli()
	obj := &store.Object{
		Bucket: bucket, Key: key, Backend: c.b.Config.Name, Path: c.path, Size: src.Size,
		ETag: src.ETag, SHA256: src.SHA256, ContentType: ctype, Meta: meta,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.commit(ctx, c, obj); err != nil {
		return err
	}
	writeXML(w, 200, struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		Xmlns        string   `xml:"xmlns,attr"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
	}{Xmlns: xmlns, LastModified: s3Time(now), ETag: `"` + obj.ETag + `"`})
	return nil
}

// streamCopy reads src from its backend and writes it to a newly placed copy.
func (s *Server) streamCopy(ctx context.Context, src *store.Object, bucket, key, ctype string, meta map[string]string) (*claim, error) {
	if err := s.budget.Charge(src.Backend, "GetObject", true); err != nil {
		return nil, errSlowDown
	}
	c, err := s.claimSpace(ctx, bucket, key, src.Size, "PutObject", nil)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if src.Size > 0 {
		resp, err := s.fleet.Get(src.Backend).Client.Get(ctx, src.Path, "")
		if err != nil {
			s.release(ctx, c, err, false)
			return nil, err
		}
		defer resp.Body.Close()
		s.budget.AddBytes(src.Backend, budget.MetricEgress, src.Size)
		body = io.LimitReader(resp.Body, src.Size)
	}
	if err := c.b.Client.Put(ctx, c.path, body, src.Size, BackendHeaders(ctype, meta)); err != nil {
		s.release(ctx, c, err, true)
		return nil, err
	}
	s.budget.AddBytes(c.b.Config.Name, budget.MetricIngress, src.Size)
	return c, nil
}

// copySource resolves X-Amz-Copy-Source and checks its preconditions.
func (s *Server) copySource(ctx context.Context, r *http.Request) (*store.Object, error) {
	raw, _, _ := strings.Cut(r.Header.Get("X-Amz-Copy-Source"), "?") // versionId: krems3 keeps no versions
	p, err := url.PathUnescape(raw)
	bad := errorf(400, "InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	if err != nil {
		return nil, bad
	}
	bucket, key, ok := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	if !ok || key == "" {
		return nil, bad
	}
	if !s.buckets[bucket] {
		return nil, errNoSuchBucket
	}
	src, err := s.lookup(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	if copyPreconditions(r, src) != 0 {
		return nil, errPrecondition
	}
	return src, nil
}

func copyPreconditions(r *http.Request, src *store.Object) int {
	h := http.Header{}
	for from, to := range map[string]string{
		"X-Amz-Copy-Source-If-Match":            "If-Match",
		"X-Amz-Copy-Source-If-None-Match":       "If-None-Match",
		"X-Amz-Copy-Source-If-Modified-Since":   "If-Modified-Since",
		"X-Amz-Copy-Source-If-Unmodified-Since": "If-Unmodified-Since",
	} {
		if v := r.Header.Get(from); v != "" {
			h.Set(to, v)
		}
	}
	if len(h) == 0 {
		return 0
	}
	return preconditions(&http.Request{Header: h}, src)
}
