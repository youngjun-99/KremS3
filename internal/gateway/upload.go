package gateway

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/youngjun-99/krems3/internal/checksum"
	"github.com/youngjun-99/krems3/internal/sigv4"
)

// upload is a client request body on its way to a backend. Its reader
// withholds the final byte until every integrity check has passed: if one
// fails, the backend sees a short body and never commits the object.
type upload struct {
	size   int64
	body   *holdReader
	md5    hash.Hash
	sha256 hash.Hash
	read   int64
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newUpload(r *http.Request, auth *sigv4.Auth) (*upload, error) {
	u := &upload{md5: md5.New(), sha256: sha256.New()}
	var src io.Reader = r.Body
	var trailers func() map[string]string
	if sigv4.IsStreaming(auth.PayloadHash) {
		n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || n < 0 {
			return nil, errMissingLength
		}
		cr, err := sigv4.NewChunkedReader(r.Body, auth)
		if err != nil {
			return nil, err
		}
		u.size, src, trailers = n, cr, cr.Trailers
	} else {
		if r.ContentLength < 0 {
			return nil, errMissingLength
		}
		u.size = r.ContentLength
	}
	if u.size > MaxObjectSize {
		return nil, errTooLarge
	}

	var expect *checksum.Expect
	if trailers != nil {
		expect = checksum.ForTrailer(r.Header)
	}
	if expect == nil {
		expect = checksum.FromHeaders(r.Header)
	}
	var wantMD5 []byte
	if v := r.Header.Get("Content-MD5"); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(b) != md5.Size {
			return nil, errorf(400, "InvalidDigest", "The Content-MD5 you specified is not valid.")
		}
		wantMD5 = b
	}
	wantSHA := ""
	if hexSHA.MatchString(auth.PayloadHash) {
		wantSHA = auth.PayloadHash
	}

	writers := []io.Writer{u.md5, u.sha256}
	if expect != nil {
		writers = append(writers, expect.Hash())
	}
	counted := &countingReader{r: io.TeeReader(src, io.MultiWriter(writers...)), n: &u.read}
	u.body = &holdReader{src: counted, check: func() error {
		if u.read != u.size {
			return errIncomplete
		}
		if wantMD5 != nil && string(u.md5.Sum(nil)) != string(wantMD5) {
			return errBadDigest
		}
		if wantSHA != "" && hex.EncodeToString(u.sha256.Sum(nil)) != wantSHA {
			return errSHAMismatch
		}
		if expect != nil {
			if trailers != nil && expect.Value == "" {
				expect.SetValue(trailers()[expect.Header])
				if expect.Value == "" {
					return errorf(400, "InvalidRequest", "x-amz-trailer announced "+expect.Header+" but the body did not carry it")
				}
			}
			if !expect.OK() {
				return errBadDigest
			}
		}
		return nil
	}}
	return u, nil
}

// drainEmpty runs the checks for a zero-length body, which is sent to the
// backend as no body at all.
func (u *upload) drainEmpty() error {
	_, err := io.Copy(io.Discard, u.body)
	return err
}

func (u *upload) etag() string      { return hex.EncodeToString(u.md5.Sum(nil)) }
func (u *upload) sha256Hex() string { return hex.EncodeToString(u.sha256.Sum(nil)) }

type countingReader struct {
	r io.Reader
	n *int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

// holdReader passes src through but keeps the last byte back until src hits
// EOF and check succeeds.
type holdReader struct {
	src      io.Reader
	check    func() error
	buf      []byte
	eof      bool
	err      error
	released int64
}

func (h *holdReader) Read(p []byte) (int, error) {
	for {
		if h.err != nil {
			return 0, h.err
		}
		if h.eof {
			if len(h.buf) == 0 {
				return 0, io.EOF
			}
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			h.released += int64(n)
			return n, nil
		}
		if len(h.buf) > 1 {
			n := copy(p, h.buf[:len(h.buf)-1])
			h.buf = h.buf[n:]
			h.released += int64(n)
			return n, nil
		}
		if cap(h.buf)-len(h.buf) < 16<<10 {
			nb := make([]byte, len(h.buf), len(h.buf)+64<<10)
			copy(nb, h.buf)
			h.buf = nb
		}
		m, err := h.src.Read(h.buf[len(h.buf):cap(h.buf)])
		h.buf = h.buf[:len(h.buf)+m]
		switch {
		case err == io.EOF:
			h.eof = true
			if cerr := h.check(); cerr != nil {
				h.err = cerr
			}
		case err != nil:
			h.err = err
		}
	}
}

// Headers kept with an object and returned on GET/HEAD.
var storedHeaders = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Expires"}

const maxUserMeta = 2 << 10

// sizeHintMeta is user metadata a client may send on CreateMultipartUpload to
// announce the upload's total size (aws s3 cp --metadata krems3-size=N, or an
// SDK's Metadata). It is meant for krems3, not the object: it is never stored
// or passed on to a backend, whatever the request.
const sizeHintMeta = "x-amz-meta-krems3-size"

// legacySizeHintMeta is what clients sent before KremS3 was renamed.
const legacySizeHintMeta = "x-amz-meta-darak-size"

func isSizeHint(header string) bool {
	return strings.EqualFold(header, sizeHintMeta) || strings.EqualFold(header, legacySizeHintMeta)
}

// maxUploadSize is the largest object S3 allows (5 TiB).
const maxUploadSize = 5 << 40

// sizeHint reads the size announced with sizeHintMeta, if any.
func sizeHint(h http.Header) (n int64, ok bool, err error) {
	for name, vals := range h {
		if !isSizeHint(name) {
			continue
		}
		n, err := strconv.ParseInt(strings.Join(vals, ","), 10, 64)
		if err != nil || n < 0 || n > maxUploadSize {
			return 0, false, errorf(400, "InvalidArgument", strings.ToLower(name)+" must be the upload's total size in bytes, from 0 to "+strconv.FormatInt(maxUploadSize, 10))
		}
		return n, true, nil
	}
	return 0, false, nil
}

// metaFromHeaders extracts what krems3 stores about an object from a PUT.
func metaFromHeaders(h http.Header) (contentType string, meta map[string]string, err error) {
	meta = map[string]string{}
	for _, name := range storedHeaders {
		v := h.Get(name)
		if name == "Content-Encoding" {
			v = stripAWSChunked(v)
		}
		if v != "" {
			meta[name] = v
		}
	}
	userSize := 0
	for name, vals := range h {
		l := strings.ToLower(name)
		if strings.HasPrefix(l, "x-amz-meta-") && !isSizeHint(l) {
			v := strings.Join(vals, ",")
			meta[l] = v
			userSize += len(l) - len("x-amz-meta-") + len(v)
		}
	}
	if userSize > maxUserMeta {
		return "", nil, errMetaTooLarge
	}
	contentType = h.Get("Content-Type")
	if contentType == "" {
		contentType = "binary/octet-stream"
	}
	return contentType, meta, nil
}

func stripAWSChunked(v string) string {
	if v == "" {
		return ""
	}
	var keep []string
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p != "" && !strings.EqualFold(p, "aws-chunked") {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, ",")
}

// backendHeaders is the metadata written alongside the bytes on a backend,
// so a bucket read without krems3's database still makes sense.
func backendHeaders(contentType string, meta map[string]string) http.Header {
	h := http.Header{}
	h.Set("Content-Type", contentType)
	for k, v := range meta {
		if strings.HasPrefix(k, "x-amz-meta-") || k == "Cache-Control" || k == "Content-Disposition" || k == "Content-Language" {
			h.Set(k, v)
		}
	}
	return h
}
