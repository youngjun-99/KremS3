package sigv4

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
)

// MaxChunkSize bounds one aws-chunked chunk. A signed chunk has to be held in
// memory until its signature is checked.
const MaxChunkSize = 16 << 20

// IsStreaming reports whether a payload hash announces an aws-chunked body.
func IsStreaming(payloadHash string) bool {
	return strings.HasPrefix(payloadHash, "STREAMING-")
}

// ChunkedReader decodes an aws-chunked request body, checking every chunk
// signature (and the trailer signature) for the signed variants. It yields
// only data whose signature has been verified.
type ChunkedReader struct {
	r        *bufio.Reader
	auth     *Auth
	signed   bool
	trailer  bool
	prevSig  string
	buf      []byte
	off      int
	done     bool
	err      error
	trailers map[string]string
}

// NewChunkedReader decodes body according to a.PayloadHash, which must be
// one of the STREAMING-* values.
func NewChunkedReader(body io.Reader, a *Auth) (*ChunkedReader, error) {
	c := &ChunkedReader{r: bufio.NewReaderSize(body, 64<<10), auth: a, prevSig: a.Signature}
	switch a.PayloadHash {
	case StreamingSigned:
		c.signed = true
	case StreamingSignedTrailer:
		c.signed, c.trailer = true, true
	case StreamingUnsignedTrailer:
		c.trailer = true
	default:
		return nil, errf("InvalidArgument", "unsupported x-amz-content-sha256 "+strconv.Quote(a.PayloadHash))
	}
	return c, nil
}

// Trailers returns the trailing headers once the body has been read to EOF.
func (c *ChunkedReader) Trailers() map[string]string { return c.trailers }

func (c *ChunkedReader) Read(p []byte) (int, error) {
	for c.off >= len(c.buf) {
		if c.err != nil {
			return 0, c.err
		}
		if c.done {
			return 0, io.EOF
		}
		if err := c.next(); err != nil {
			c.err = err
			return 0, err
		}
	}
	n := copy(p, c.buf[c.off:])
	c.off += n
	return n, nil
}

func (c *ChunkedReader) line() (string, error) {
	var b []byte
	for {
		part, isPrefix, err := c.r.ReadLine()
		if err != nil {
			if err == io.EOF {
				return "", errf("IncompleteBody", "unexpected end of chunked body")
			}
			return "", err
		}
		b = append(b, part...)
		if len(b) > 4096 {
			return "", errf("InvalidChunkSizeError", "chunk header too long")
		}
		if !isPrefix {
			return string(b), nil
		}
	}
}

func (c *ChunkedReader) next() error {
	header, err := c.line()
	if err != nil {
		return err
	}
	sizeHex, ext, _ := strings.Cut(header, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
	if err != nil || size < 0 {
		return errf("InvalidChunkSizeError", "malformed chunk size")
	}
	if size > MaxChunkSize {
		return errf("InvalidChunkSizeError", "chunk too large")
	}
	var sig string
	if c.signed {
		v, ok := strings.CutPrefix(strings.TrimSpace(ext), "chunk-signature=")
		if !ok {
			return errf("SignatureDoesNotMatch", "missing chunk signature")
		}
		sig = v
	}

	if cap(c.buf) < int(size) {
		c.buf = make([]byte, size)
	}
	c.buf = c.buf[:size]
	c.off = 0
	if _, err := io.ReadFull(c.r, c.buf); err != nil {
		return errf("IncompleteBody", "chunk shorter than its declared size")
	}
	if size > 0 {
		if crlf, err := c.line(); err != nil || crlf != "" {
			return errf("IncompleteBody", "missing CRLF after chunk data")
		}
	}

	if c.signed {
		sum := sha256.Sum256(c.buf)
		sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.auth.AmzDate + "\n" + c.auth.Scope + "\n" + c.prevSig + "\n" + EmptySHA256 + "\n" + hex.EncodeToString(sum[:])
		want := hex.EncodeToString(hmacSHA256(c.auth.SigningKey, sts))
		if !hmac.Equal([]byte(want), []byte(sig)) {
			return errf("SignatureDoesNotMatch", "chunk signature does not match")
		}
		c.prevSig = sig
	}

	if size == 0 {
		c.done = true
		return c.finish()
	}
	return nil
}

// finish reads what follows the final zero-length chunk: either a blank line
// or, for the trailer variants, the trailing headers and a blank line.
func (c *ChunkedReader) finish() error {
	if !c.trailer {
		// Some clients end right after the final chunk header.
		l, err := c.line()
		if err != nil {
			return nil
		}
		if l != "" {
			return errf("IncompleteBody", "unexpected data after final chunk")
		}
		return nil
	}
	c.trailers = map[string]string{}
	var canon bytes.Buffer
	var trailerSig string
	for {
		l, err := c.line()
		if err != nil {
			break // tolerate a missing final blank line
		}
		if l == "" {
			break
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			return errf("MalformedTrailerError", "malformed trailer line")
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "x-amz-trailer-signature" {
			trailerSig = v
			continue
		}
		c.trailers[k] = v
		canon.WriteString(k + ":" + v + "\n")
	}
	if c.signed {
		if trailerSig == "" {
			return errf("SignatureDoesNotMatch", "missing trailer signature")
		}
		sts := "AWS4-HMAC-SHA256-TRAILER\n" + c.auth.AmzDate + "\n" + c.auth.Scope + "\n" + c.prevSig + "\n" + SHA256Hex(canon.Bytes())
		want := hex.EncodeToString(hmacSHA256(c.auth.SigningKey, sts))
		if !hmac.Equal([]byte(want), []byte(trailerSig)) {
			return errf("SignatureDoesNotMatch", "trailer signature does not match")
		}
	}
	return nil
}
