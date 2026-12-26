// Package gateway serves the S3 API in front of krems3's backends.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/sigv4"
	"github.com/youngjun-99/krems3/internal/store"
)

// MaxObjectSize is the largest single PUT or copy (S3's own limit).
const MaxObjectSize = 5 << 30

// Backend pairs a backend's configuration with its client.
type Backend = fleet.Backend

type Server struct {
	cfg      *config.Config
	st       *store.Store
	budget   *budget.Budget
	fleet    *fleet.Fleet
	buckets  map[string]bool
	verifier *sigv4.Verifier
	log      *slog.Logger
	started  time.Time
	wakeJobs func()
	noteRead func(bucket, key string)
	public   map[string]bool // buckets /-/r/ serves without a signature
	Now      func() time.Time

	mu      sync.Mutex
	mpuFail map[string]mpuFailure // bucket/key -> backends a recent upload outgrew
}

type Options struct {
	Config   *config.Config
	Store    *store.Store
	Budget   *budget.Budget
	Fleet    *fleet.Fleet // the backends; may change while krems3 runs
	Logger   *slog.Logger
	WakeJobs func()                   // called when copies are queued for deletion
	NoteRead func(bucket, key string) // called for every object read a backend serves
}

func New(o Options) *Server {
	s := &Server{
		cfg:      o.Config,
		st:       o.Store,
		budget:   o.Budget,
		fleet:    o.Fleet,
		buckets:  map[string]bool{},
		log:      o.Logger,
		started:  time.Now().UTC(),
		wakeJobs: o.WakeJobs,
		noteRead: o.NoteRead,
		public:   map[string]bool{},
		Now:      time.Now,
		mpuFail:  map[string]mpuFailure{},
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.wakeJobs == nil {
		s.wakeJobs = func() {}
	}
	if s.noteRead == nil {
		s.noteRead = func(string, string) {}
	}
	for _, b := range o.Config.Buckets {
		s.buckets[b] = true
	}
	for _, b := range o.Config.Redirect.PublicBuckets {
		s.public[b] = true
	}
	keys := map[string]string{}
	for _, k := range o.Config.Auth.Keys {
		keys[k.AccessKey] = k.SecretKey
	}
	s.verifier = &sigv4.Verifier{
		Lookup: func(ak string) (string, bool) { sk, ok := keys[ak]; return sk, ok },
		Now:    func() time.Time { return s.Now() },
	}
	return s
}

func newRequestID() string {
	var b [8]byte
	rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ServeHTTP serves the public S3 API: every request must be signed.
func (s *Server) ServeHTTP(rw http.ResponseWriter, r *http.Request) { s.handle(rw, r, false) }

// handle serves one S3 request. trusted skips signature verification; only
// Internal sets it, so nothing a client sends can turn it on.
func (s *Server) handle(rw http.ResponseWriter, r *http.Request, trusted bool) {
	start := time.Now()
	w := &statusWriter{ResponseWriter: rw}
	reqID := newRequestID()
	w.Header().Set("X-Amz-Request-Id", reqID)
	w.Header().Set("Server", "krems3")

	op, err := s.serve(w, r, trusted)
	if err != nil {
		ae := toAPIError(err)
		if ae == errInternal {
			s.log.Error("request failed", "id", reqID, "op", op, "path", r.URL.Path, "internal", trusted, "err", err)
		}
		if w.status == 0 {
			writeError(w, r, ae)
		}
	}
	s.log.Debug("request", "id", reqID, "op", op, "method", r.Method, "path", r.URL.Path, "internal", trusted,
		"status", w.status, "bytes", w.bytes, "ms", time.Since(start).Milliseconds())
}

// serve routes one request and returns the S3 operation name it handled.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, trusted bool) (string, error) {
	if r.URL.Path == "/-/healthz" {
		w.Write([]byte("ok\n"))
		return "Health", nil
	}

	if path, ok := strings.CutPrefix(r.URL.Path, readPrefix); ok {
		return "Read", s.read(w, r, path)
	}

	q := sigv4.ParseQuery(r.URL.RawQuery)
	auth := internalAuth
	if !trusted {
		var err error
		if auth, err = s.verifier.Verify(r, q); err != nil {
			return "Auth", err
		}
	}

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket == "" {
		if r.Method != http.MethodGet {
			return "ListBuckets", errMethod
		}
		return "ListBuckets", s.listBuckets(w)
	}
	if !s.buckets[bucket] {
		return "Bucket", errNoSuchBucket
	}

	ctx := r.Context()
	if key == "" {
		switch r.Method {
		case http.MethodGet:
			switch {
			case q.Has("location"):
				return "GetBucketLocation", s.bucketLocation(w)
			case q.Has("versioning"):
				writeXML(w, 200, versioningConfiguration{Xmlns: xmlns})
				return "GetBucketVersioning", nil
			case q.Has("uploads"):
				return "ListMultipartUploads", s.listUploads(ctx, w, q, bucket)
			case hasSubresource(q):
				return "Bucket", errNotImplemented
			case q.Get("list-type") == "2":
				return "ListObjectsV2", s.listObjects(ctx, w, q, bucket, true)
			default:
				return "ListObjects", s.listObjects(ctx, w, q, bucket, false)
			}
		case http.MethodHead:
			w.Header().Set("X-Amz-Bucket-Region", s.cfg.Region)
			w.WriteHeader(200)
			return "HeadBucket", nil
		case http.MethodPut:
			if hasSubresource(q) {
				return "Bucket", errNotImplemented
			}
			w.WriteHeader(200) // the bucket exists and belongs to the caller
			return "CreateBucket", nil
		case http.MethodPost:
			if q.Has("delete") {
				return "DeleteObjects", s.deleteObjects(ctx, w, r, bucket)
			}
			return "Bucket", errNotImplemented
		}
		return "Bucket", errMethod
	}

	if hasSubresource(q) && !q.Has("tagging") {
		return "Object", errNotImplemented
	}
	if q.Has("uploadId") {
		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				return "UploadPartCopy", s.uploadPartCopy(ctx, w, r, q, bucket, key)
			}
			return "UploadPart", s.uploadPart(ctx, w, r, auth, q, bucket, key)
		case http.MethodPost:
			return "CompleteMultipartUpload", s.completeMultipart(ctx, w, r, q, bucket, key)
		case http.MethodDelete:
			return "AbortMultipartUpload", s.abortMultipart(ctx, w, q, bucket, key)
		case http.MethodGet:
			return "ListParts", s.listParts(ctx, w, q, bucket, key)
		}
		return "Multipart", errMethod
	}
	if q.Has("tagging") {
		// krems3 keeps no tags; clients such as the aws CLI read them before
		// copying an object.
		if r.Method == http.MethodGet {
			if _, err := s.lookup(ctx, bucket, key); err != nil {
				return "GetObjectTagging", err
			}
			writeXML(w, 200, tagging{Xmlns: xmlns})
			return "GetObjectTagging", nil
		}
		return "ObjectTagging", errNotImplemented
	}
	if q.Has("partNumber") && q.Get("partNumber") != "1" {
		// krems3 does not keep part boundaries once an upload completes.
		return "Object", errorf(400, "InvalidPartNumber", "The requested partnumber is not satisfiable")
	}
	switch r.Method {
	case http.MethodPost:
		if q.Has("uploads") {
			return "CreateMultipartUpload", s.createMultipart(ctx, w, r, bucket, key)
		}
		return "Object", errNotImplemented
	case http.MethodPut:
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			return "CopyObject", s.copyObject(ctx, w, r, bucket, key)
		}
		return "PutObject", s.putObject(ctx, w, r, auth, bucket, key)
	case http.MethodGet:
		return "GetObject", s.getObject(ctx, w, r, q, bucket, key)
	case http.MethodHead:
		return "HeadObject", s.headObject(ctx, w, r, bucket, key)
	case http.MethodDelete:
		return "DeleteObject", s.deleteObject(ctx, w, bucket, key)
	}
	return "Object", errMethod
}

// Subresources krems3 does not implement; their presence must not be
// mistaken for a plain object or bucket request.
var subresources = []string{
	"acl", "policy", "cors", "lifecycle", "tagging", "website", "logging",
	"notification", "replication", "encryption", "object-lock", "retention",
	"legal-hold", "torrent", "restore", "select", "accelerate", "requestPayment",
	"inventory", "metrics", "analytics", "ownershipControls", "publicAccessBlock",
	"intelligent-tiering", "attributes", "policyStatus",
}

type tagging struct {
	XMLName xml.Name `xml:"Tagging"`
	Xmlns   string   `xml:"xmlns,attr"`
	TagSet  struct{} `xml:"TagSet"`
}

func hasSubresource(q map[string][]string) bool {
	for _, k := range subresources {
		if _, ok := q[k]; ok {
			return true
		}
	}
	return false
}

// placement lists backends to try for a new copy of size bytes: hot backends
// in config order, then cold ones with the most free space first. Backends
// being emptied are left out.
func (s *Server) placement(ctx context.Context) ([]*Backend, map[string]int64, error) {
	used, err := s.st.UsedBytes(ctx)
	if err != nil {
		return nil, nil, err
	}
	var hot, cold []*Backend
	for _, b := range s.fleet.List() {
		if b.Draining {
			continue
		}
		if b.Config.Tier == config.Hot {
			hot = append(hot, b)
		} else {
			cold = append(cold, b)
		}
	}
	free := func(b *Backend) int64 { return int64(b.Config.QuotaBytes) - used[b.Config.Name] }
	sort.SliceStable(cold, func(i, j int) bool { return free(cold[i]) > free(cold[j]) })
	return append(hot, cold...), used, nil
}

// Fleet is the set of backends the gateway stores into.
func (s *Server) Fleet() *fleet.Fleet { return s.fleet }
