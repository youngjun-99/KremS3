package console

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/store"
)

type objectSummary struct {
	Key         string `json:"key"`
	Size        int64  `json:"size"`
	ETag        string `json:"etag"`
	ContentType string `json:"content_type"`
	Backend     string `json:"backend"`
	Tier        string `json:"tier"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	LastReadAt  int64  `json:"last_read_at"`
}

type objectDetail struct {
	objectSummary
	Bucket string            `json:"bucket"`
	SHA256 string            `json:"sha256"`
	Path   string            `json:"path"`
	Meta   map[string]string `json:"meta"`
}

// tier names the backend's tier, or nothing when every backend is in one.
func (c *Console) tier(backend string) string {
	if b := c.fleet.Get(backend); b != nil && c.fleet.Tiered() {
		return string(b.Config.Tier)
	}
	return ""
}

func (c *Console) summary(o *store.Object) objectSummary {
	return objectSummary{Key: o.Key, Size: o.Size, ETag: o.ETag, ContentType: o.ContentType, Backend: o.Backend,
		Tier: c.tier(o.Backend), CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, LastReadAt: o.LastReadAt}
}

func (c *Console) detail(o *store.Object) objectDetail {
	meta := o.Meta
	if meta == nil {
		meta = map[string]string{}
	}
	return objectDetail{objectSummary: c.summary(o), Bucket: o.Bucket, SHA256: o.SHA256, Path: o.Path, Meta: meta}
}

// bucket returns a configured bucket named in the query or the body.
func (c *Console) bucket(name string) (string, error) {
	if name == "" {
		return "", invalid("bucket is required")
	}
	if !slices.Contains(c.cfg.Buckets, name) {
		return "", notFound("no such bucket " + name)
	}
	return name, nil
}

func (c *Console) bucketKey(r *http.Request) (string, string, error) {
	q := r.URL.Query()
	bucket, err := c.bucket(q.Get("bucket"))
	if err != nil {
		return "", "", err
	}
	key := q.Get("key")
	if key == "" {
		return "", "", invalid("key is required")
	}
	return bucket, key, nil
}

// intParam reads a non-negative integer query parameter, clamped to max.
func intParam(q url.Values, name string, def, max int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, invalid(name + " must be a non-negative integer")
	}
	return min(n, max), nil
}

func (c *Console) listBuckets(w http.ResponseWriter, r *http.Request, _ *principal) error {
	counts, err := c.st.BucketObjects(r.Context())
	if err != nil {
		return err
	}
	type bucketView struct {
		Name        string `json:"name"`
		ObjectCount int64  `json:"object_count"`
		Bytes       int64  `json:"bytes"`
	}
	out := make([]bucketView, 0, len(c.cfg.Buckets))
	for _, b := range c.cfg.Buckets {
		out = append(out, bucketView{Name: b, ObjectCount: counts[b][0], Bytes: counts[b][1]})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (c *Console) listObjects(w http.ResponseWriter, r *http.Request, _ *principal) error {
	q := r.URL.Query()
	bucket, err := c.bucket(q.Get("bucket"))
	if err != nil {
		return err
	}
	limit, err := intParam(q, "limit", 200, 1000)
	if err != nil {
		return err
	}
	if limit == 0 {
		limit = 200
	}
	page, err := c.gw.List(r.Context(), bucket, q.Get("prefix"), q.Get("delimiter"), q.Get("marker"), limit)
	if err != nil {
		return err
	}
	out := struct {
		Prefixes   []string        `json:"prefixes"`
		Objects    []objectSummary `json:"objects"`
		NextMarker string          `json:"next_marker"`
		Truncated  bool            `json:"truncated"`
	}{Prefixes: page.Prefixes, Objects: []objectSummary{}, NextMarker: page.NextMarker, Truncated: page.Truncated}
	if out.Prefixes == nil {
		out.Prefixes = []string{}
	}
	for _, o := range page.Objects {
		out.Objects = append(out.Objects, c.summary(o))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (c *Console) getObject(w http.ResponseWriter, r *http.Request, _ *principal) error {
	bucket, key, err := c.bucketKey(r)
	if err != nil {
		return err
	}
	o, err := c.st.Get(r.Context(), bucket, key)
	if errors.Is(err, store.ErrNotFound) {
		return notFound("no such object")
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, c.detail(o))
	return nil
}

// downloadObject streams an object through the gateway's GetObject, so the
// read is charged to the backend's budget like any other.
func (c *Console) downloadObject(w http.ResponseWriter, r *http.Request, p *principal) error {
	bucket, key, err := c.bucketKey(r)
	if err != nil {
		return err
	}
	if r.Method != http.MethodHead && p.user.Role != store.RoleAdmin {
		if err := c.viewerDownload(r, p, bucket, key); err != nil {
			return err
		}
	}
	name := key[strings.LastIndexByte(key, '/')+1:]
	if name == "" {
		name = "download"
	}
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead // answered from the database: no backend read
	}
	d := &download{w: w, header: http.Header{}, filename: name}
	c.s3.ServeHTTP(d, s3Request(r.Context(), method, bucket, key, nil, nil, nil, 0))
	if d.status == 0 || d.status == http.StatusOK {
		return nil
	}
	return s3Error(d.status, d.errBody.Bytes())
}

// viewerDownload counts a download by a viewer, or refuses it when it would eat
// into what the applications need (see viewerDownloads).
func (c *Console) viewerDownload(r *http.Request, p *principal, bucket, key string) error {
	o, err := c.st.Get(r.Context(), bucket, key)
	if errors.Is(err, store.ErrNotFound) {
		return notFound("no such object")
	}
	if err != nil {
		return err
	}
	if c.budget.Headroom(o.Backend, "GetObject") <= viewerReserve {
		return errorf(http.StatusTooManyRequests, "slow_down", "the rest of this month's requests on "+o.Backend+" is kept for applications; ask an admin for the file")
	}
	id := strconv.FormatInt(p.user.ID, 10)
	if wait, blocked := c.downloads.blocked(id); blocked {
		e := errorf(http.StatusTooManyRequests, "slow_down", "you have reached today's download limit; try again later")
		e.retryAfter = wait
		return e
	}
	c.downloads.fail(id)
	return nil
}

// putObject stores the request body through the gateway's PutObject.
func (c *Console) putObject(w http.ResponseWriter, r *http.Request, _ *principal) error {
	bucket, key, err := c.bucketKey(r)
	if err != nil {
		return err
	}
	if r.ContentLength < 0 {
		return invalid("Content-Length is required")
	}
	if r.ContentLength > gateway.MaxObjectSize {
		return invalid("objects larger than 5 GiB need a multipart upload")
	}
	hdr := http.Header{}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		hdr.Set("Content-Type", ct)
	}
	if md5 := r.Header.Get("Content-MD5"); md5 != "" {
		hdr.Set("Content-MD5", md5)
	}
	if _, err := c.call(s3Request(r.Context(), http.MethodPut, bucket, key, nil, hdr, r.Body, r.ContentLength)); err != nil {
		return err
	}
	o, err := c.st.Get(r.Context(), bucket, key)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, c.detail(o))
	return nil
}

func (c *Console) deleteObject(w http.ResponseWriter, r *http.Request, _ *principal) error {
	bucket, key, err := c.bucketKey(r)
	if err != nil {
		return err
	}
	// S3 answers 204 for a key that is not there; the console says 404.
	if _, err := c.st.Get(r.Context(), bucket, key); errors.Is(err, store.ErrNotFound) {
		return notFound("no such object")
	} else if err != nil {
		return err
	}
	if _, err := c.call(s3Request(r.Context(), http.MethodDelete, bucket, key, nil, nil, nil, 0)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type deleteError struct {
	Key   string `json:"key"`
	Error string `json:"error"`
}

// deleteObjects removes up to 1000 keys through the gateway's
// DeleteObjects. Like S3, a key that was not there counts as deleted.
func (c *Console) deleteObjects(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req struct {
		Bucket string   `json:"bucket"`
		Keys   []string `json:"keys"`
	}
	if err := readJSON(w, r, 8<<20, &req); err != nil {
		return err
	}
	bucket, err := c.bucket(req.Bucket)
	if err != nil {
		return err
	}
	if len(req.Keys) == 0 || len(req.Keys) > 1000 {
		return invalid("keys must list 1 to 1000 keys")
	}
	out := struct {
		Deleted []string      `json:"deleted"`
		Errors  []deleteError `json:"errors"`
	}{Deleted: []string{}, Errors: []deleteError{}}

	var batch []string
	for _, k := range req.Keys {
		switch {
		case k == "":
			out.Errors = append(out.Errors, deleteError{Key: k, Error: "empty key"})
		case xmlSafe(k):
			batch = append(batch, k)
		default:
			// XML cannot carry this key: delete it on its own.
			if _, err := c.call(s3Request(r.Context(), http.MethodDelete, bucket, k, nil, nil, nil, 0)); err != nil {
				out.Errors = append(out.Errors, deleteError{Key: k, Error: errMessage(err)})
			} else {
				out.Deleted = append(out.Deleted, k)
			}
		}
	}
	if len(batch) > 0 {
		type object struct {
			Key string `xml:"Key"`
		}
		doc := struct {
			XMLName xml.Name `xml:"Delete"`
			Quiet   bool     `xml:"Quiet"`
			Objects []object `xml:"Object"`
		}{}
		for _, k := range batch {
			doc.Objects = append(doc.Objects, object{k})
		}
		body, err := xml.Marshal(doc)
		if err != nil {
			return err
		}
		res, err := c.call(s3Request(r.Context(), http.MethodPost, bucket, "", url.Values{"delete": {""}},
			http.Header{"Content-Type": {"application/xml"}}, strings.NewReader(string(body)), int64(len(body))))
		if err != nil {
			return err
		}
		var result struct {
			Deleted []object `xml:"Deleted"`
			Errors  []struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			} `xml:"Error"`
		}
		if err := xml.Unmarshal(res.body.Bytes(), &result); err != nil {
			return err
		}
		for _, d := range result.Deleted {
			out.Deleted = append(out.Deleted, d.Key)
		}
		for _, e := range result.Errors {
			out.Errors = append(out.Errors, deleteError{Key: e.Key, Error: e.Message})
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
