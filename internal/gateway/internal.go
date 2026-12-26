package gateway

import (
	"context"
	"net/http"

	"github.com/youngjun-99/krems3/internal/sigv4"
	"github.com/youngjun-99/krems3/internal/store"
)

// Internal returns a handler for S3 requests that krems3 itself makes — the
// admin console's uploads, downloads, deletes and aborts. They take exactly
// the public API's path (placement, quotas, request budgets, MD5/SHA-256,
// metadata, delete jobs) except that SigV4 verification is skipped, because
// the caller has already authenticated its user.
//
// The handler must never be mounted on a listener. The console calls it in
// process with requests it builds itself; the public listener serves the
// Server directly, which always verifies, and no header or query parameter
// switches between the two.
func (s *Server) Internal() http.Handler { return internalHandler{s} }

type internalHandler struct{ s *Server }

func (h internalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.s.handle(w, r, true) }

// internalAuth stands in for a verified signature on internal requests: the
// body is not covered by a payload hash, but its MD5 and SHA-256 are still
// computed and a Content-MD5 header is still checked.
var internalAuth = &sigv4.Auth{PayloadHash: sigv4.UnsignedPayload}

// Page is one page of a bucket listing.
type Page struct {
	Objects    []*store.Object
	Prefixes   []string
	NextMarker string // the last key or common prefix returned; resume after it
	Truncated  bool
}

// List returns up to maxKeys keys and common prefixes of bucket after
// marker, exactly as ListObjects would (byte order, keys containing delim
// after prefix folded into common prefixes), answered from the database.
func (s *Server) List(ctx context.Context, bucket, prefix, delim, marker string, maxKeys int) (*Page, error) {
	if maxKeys <= 0 {
		return &Page{}, nil
	}
	l, err := s.collect(ctx, bucket, prefix, delim, marker, maxKeys)
	if err != nil {
		return nil, err
	}
	p := &Page{Objects: l.objects, Prefixes: l.prefixes, Truncated: l.truncated}
	if l.truncated {
		p.NextMarker = l.last
	}
	return p, nil
}
