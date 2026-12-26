// Package checksum computes the additional checksums S3 clients may send
// (x-amz-checksum-crc32, -crc32c, -crc64nvme, -sha1, -sha256), so krems3 can
// verify an upload before it lets the backend commit it.
package checksum

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"strings"
)

const headerPrefix = "x-amz-checksum-"

var nvmeTable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

type crc64Hash struct{ crc uint64 }

func (h *crc64Hash) Write(p []byte) (int, error) {
	h.crc = crc64.Update(h.crc, nvmeTable, p)
	return len(p), nil
}
func (h *crc64Hash) Sum(b []byte) []byte {
	c := h.crc
	return append(b, byte(c>>56), byte(c>>48), byte(c>>40), byte(c>>32), byte(c>>24), byte(c>>16), byte(c>>8), byte(c))
}
func (h *crc64Hash) Reset()         { h.crc = 0 }
func (h *crc64Hash) Size() int      { return 8 }
func (h *crc64Hash) BlockSize() int { return 1 }

// New returns a hash for an algorithm name ("crc32", "crc32c", "crc64nvme",
// "sha1", "sha256"), or nil if krems3 does not know it.
func New(alg string) hash.Hash {
	switch strings.ToLower(alg) {
	case "crc32":
		return crc32.NewIEEE()
	case "crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "crc64nvme":
		return &crc64Hash{}
	case "sha1":
		return sha1.New()
	case "sha256":
		return sha256.New()
	}
	return nil
}

// Expect is a checksum an upload must match.
type Expect struct {
	Header string // e.g. x-amz-checksum-crc32
	Value  string // base64, as sent
	h      hash.Hash
}

// Hash is what the upload's bytes must be written to.
func (e *Expect) Hash() hash.Hash { return e.h }

// OK reports whether what was written matches.
func (e *Expect) OK() bool {
	return base64.StdEncoding.EncodeToString(e.h.Sum(nil)) == e.Value
}

// FromHeaders finds a checksum header sent with the request itself.
func FromHeaders(h http.Header) *Expect {
	for name, vals := range h {
		l := strings.ToLower(name)
		if alg, ok := strings.CutPrefix(l, headerPrefix); ok && alg != "algorithm" && len(vals) > 0 {
			if hh := New(alg); hh != nil {
				return &Expect{Header: l, Value: vals[0], h: hh}
			}
		}
	}
	return nil
}

// ForTrailer prepares a checksum announced by x-amz-trailer; its value is
// only known once the body has been read.
func ForTrailer(h http.Header) *Expect {
	name := strings.ToLower(strings.TrimSpace(h.Get("X-Amz-Trailer")))
	alg, ok := strings.CutPrefix(name, headerPrefix)
	if !ok {
		return nil
	}
	hh := New(alg)
	if hh == nil {
		return nil
	}
	return &Expect{Header: name, h: hh}
}

// SetValue fills in a trailer checksum's value.
func (e *Expect) SetValue(v string) { e.Value = v }
