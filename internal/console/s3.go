package console

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// The console's object operations are S3 requests answered by the
// gateway's Internal handler in this process. Nothing listens for them:
// they are built here and handed to the handler directly.

func s3Request(ctx context.Context, method, bucket, key string, query url.Values, hdr http.Header, body io.Reader, size int64) *http.Request {
	r, err := http.NewRequestWithContext(ctx, method, "http://krems3-console/", nil)
	if err != nil {
		panic(err) // only an invalid method gets here
	}
	// Set the decoded path directly: keys may hold anything, including
	// characters a URL parser would treat specially.
	r.URL.Path = "/" + bucket + "/" + key
	r.URL.RawQuery = query.Encode()
	for k, vs := range hdr {
		r.Header[k] = vs
	}
	if body == nil || size == 0 {
		r.Body, r.ContentLength = http.NoBody, 0
	} else {
		r.Body, r.ContentLength = io.NopCloser(body), size
	}
	return r
}

// capture buffers a gateway answer. Only for answers that are small: errors,
// PUT, DELETE and DeleteObjects results.
type capture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newCapture() *capture { return &capture{header: http.Header{}} }

func (c *capture) Header() http.Header { return c.header }

func (c *capture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func (c *capture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if c.body.Len() < 8<<20 {
		c.body.Write(p)
	}
	return len(p), nil
}

// call runs one S3 request through the gateway, returning its answer or the
// error it amounts to.
func (c *Console) call(r *http.Request) (*capture, error) {
	res := newCapture()
	c.s3.ServeHTTP(res, r)
	if res.status == 0 {
		res.status = http.StatusOK
	}
	if res.status >= 300 {
		return nil, s3Error(res.status, res.body.Bytes())
	}
	return res, nil
}

// s3Error turns an S3 error answer into the console's JSON error.
func s3Error(status int, body []byte) error {
	var x struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	xml.Unmarshal(body, &x)
	msg := x.Message
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch x.Code {
	case "NoSuchKey", "NoSuchBucket", "NoSuchUpload":
		return notFound(msg)
	case "SlowDown":
		return errorf(http.StatusTooManyRequests, "slow_down", msg)
	case "InsufficientStorage":
		return errorf(http.StatusInsufficientStorage, "no_storage", msg)
	}
	if status >= 500 {
		return errorf(http.StatusInternalServerError, "internal", msg)
	}
	return invalid(msg)
}

// download passes a successful GetObject answer straight through to the
// browser as an attachment, and holds back an error answer for s3Error.
type download struct {
	w        http.ResponseWriter
	header   http.Header
	status   int
	errBody  bytes.Buffer
	filename string
}

func (d *download) Header() http.Header { return d.header }

func (d *download) WriteHeader(code int) {
	if d.status != 0 {
		return
	}
	d.status = code
	if code != http.StatusOK {
		return
	}
	h := d.w.Header()
	for _, k := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified"} {
		if v := d.header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+encodeRFC5987(d.filename))
	h.Set("Content-Security-Policy", "sandbox")
	d.w.WriteHeader(code)
}

func (d *download) Write(p []byte) (int, error) {
	if d.status == 0 {
		d.WriteHeader(http.StatusOK)
	}
	if d.status == http.StatusOK {
		return d.w.Write(p)
	}
	if d.errBody.Len() < 64<<10 {
		d.errBody.Write(p)
	}
	return len(p), nil
}

func (d *download) Flush() {
	if f, ok := d.w.(http.Flusher); ok && d.status == http.StatusOK {
		f.Flush()
	}
}

// encodeRFC5987 percent-encodes s for a filename* parameter.
func encodeRFC5987(s string) string {
	const attrChars = "!#$&+-.^_`|~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < utf8.RuneSelf && (ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.IndexByte(attrChars, ch) >= 0) {
			b.WriteByte(ch)
			continue
		}
		b.WriteString("%" + strings.ToUpper(hexByte(ch)))
	}
	return b.String()
}

func hexByte(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0xf]})
}

// xmlSafe reports whether key survives a trip through an XML document
// unchanged (XML 1.0 cannot carry most control characters).
func xmlSafe(key string) bool {
	if !utf8.ValidString(key) {
		return false
	}
	for _, r := range key {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
		case r < 0x20, r >= 0xD800 && r < 0xE000, r == 0xFFFE, r == 0xFFFF:
			return false
		}
	}
	return true
}
