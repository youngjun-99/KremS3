package gateway

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/sigv4"
	"github.com/youngjun-99/krems3/internal/store"
)

// readPrefix is where images are read over plain HTTP: /-/r/<bucket>/<key>.
// "-" cannot be a bucket name, so nothing in the S3 API is hidden by it.
const readPrefix = "/-/r/"

// read serves GET and HEAD /-/r/<bucket>/<key>. An object on a backend with a
// redirect mode is answered with a 302 to the backend's own copy; any other
// is streamed as GetObject would. Buckets not listed in
// redirect.public_buckets need a signature.
func (s *Server) read(w http.ResponseWriter, r *http.Request, path string) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return errMethod
	}
	bucket, key, _ := strings.Cut(path, "/")
	if !s.public[bucket] {
		if _, err := s.verifier.Verify(r, sigv4.ParseQuery(r.URL.RawQuery)); err != nil {
			return err
		}
	}
	if !s.buckets[bucket] {
		return errNoSuchBucket
	}
	if key == "" {
		return errNoSuchKey
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ctx := r.Context()
	if r.Method == http.MethodHead {
		return s.headObject(ctx, w, r, bucket, key)
	}
	o, err := s.lookup(ctx, bucket, key)
	if err != nil {
		return err
	}
	b := s.fleet.Get(o.Backend)
	// The backend's copy does not carry Content-Encoding, so a browser sent
	// there would not decode it.
	if b == nil || b.Config.Redirect.Mode == "" || o.Meta["Content-Encoding"] != "" || preconditions(r, o) != 0 {
		return s.getObject(ctx, w, r, nil, bucket, key)
	}
	// The reader's request goes to the backend unseen; count it here.
	if err := s.budget.Charge(o.Backend, "GetObject", true); err != nil {
		return errSlowDown
	}
	s.noteRead(bucket, key)
	w.Header().Set("Location", redirectURL(b, o, s.Now()))
	// The object may be overwritten or moved, so the answer is asked for
	// again each time. The target stays the same, and is what browsers cache.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusFound)
	return nil
}

func redirectURL(b *Backend, o *store.Object, now time.Time) string {
	rd := b.Config.Redirect
	if rd.Mode == config.RedirectPublic {
		return strings.TrimRight(rd.URL, "/") + "/" + sigv4.URIEncode(o.Path, false)
	}
	// Signing at the start of the current TTL window gives every reader in
	// it the same URL; two TTLs of validity leave the last one a full TTL.
	ttl := time.Duration(rd.TTL)
	return b.Client.PresignGet(o.Path, now.Truncate(ttl), 2*ttl, url.Values{})
}
