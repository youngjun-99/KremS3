// Package backend is a small S3 client for the buckets krems3 stores data in.
// It signs with UNSIGNED-PAYLOAD and always sends Content-Length, so uploads
// stream straight through without being buffered or hashed twice.
package backend

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/sigv4"
)

// Error is a non-2xx answer from a backend.
type Error struct {
	Backend string
	Op      string
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("backend %s: %s: %d %s: %s", e.Backend, e.Op, e.Status, e.Code, e.Message)
}

// IsStatus reports whether err is a backend Error with the given status.
func IsStatus(err error, status int) bool {
	e, ok := err.(*Error)
	return ok && e.Status == status
}

type Client struct {
	Name   string
	bucket string
	base   *url.URL
	signer *sigv4.Signer
	hc     *http.Client
}

// DefaultHTTPClient has connection timeouts but no overall deadline: bodies
// can be large, so callers bound requests with their context.
func DefaultHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}}
}

func New(c config.Backend, hc *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(c.Endpoint, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("backend %s: invalid endpoint %q", c.Name, c.Endpoint)
	}
	if hc == nil {
		hc = DefaultHTTPClient()
	}
	return &Client{
		Name:   c.Name,
		bucket: c.Bucket,
		base:   u,
		signer: &sigv4.Signer{Credentials: sigv4.Credentials{AccessKey: c.AccessKeyID, SecretKey: c.SecretAccessKey}, Region: c.Region},
		hc:     hc,
	}, nil
}

// objectURL addresses path in the backend bucket, path-style.
func (c *Client) objectURL(path string, q url.Values) *url.URL {
	u := *c.base
	prefix := strings.TrimRight(c.base.Path, "/")
	u.Path = prefix + "/" + c.bucket + "/" + path
	u.RawPath = sigv4.URIEncode(prefix, false) + "/" + sigv4.URIEncode(c.bucket, false) + "/" + sigv4.URIEncode(path, false)
	u.RawQuery = sigv4.CanonicalQuery(q)
	return &u
}

func (c *Client) do(ctx context.Context, op, method string, u *url.URL, body io.Reader, size int64, hdr http.Header, payloadHash string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	// NewRequest re-parses the URL; keep the exact encoding we sign.
	req.URL = u
	if body == nil || size == 0 {
		req.Body = http.NoBody
		req.GetBody = nil
		req.ContentLength = 0
	} else {
		req.ContentLength = size
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	c.signer.Sign(req, payloadHash)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("backend %s: %s: %w", c.Name, op, err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		defer resp.Body.Close()
		return nil, c.readError(op, resp)
	}
	return resp, nil
}

func (c *Client) readError(op string, resp *http.Response) error {
	e := &Error{Backend: c.Name, Op: op, Status: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var x struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(raw, &x) == nil {
		e.Code, e.Message = x.Code, x.Message
	}
	if e.Code == "" {
		e.Code = http.StatusText(resp.StatusCode)
	}
	return e
}

// Put uploads exactly size bytes from body to path.
func (c *Client) Put(ctx context.Context, path string, body io.Reader, size int64, hdr http.Header) error {
	resp, err := c.do(ctx, "PutObject", http.MethodPut, c.objectURL(path, nil), body, size, hdr, sigv4.UnsignedPayload)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

// Get opens path, optionally a byte range ("bytes=0-99"). The caller closes
// the response body.
func (c *Client) Get(ctx context.Context, path, rangeHeader string) (*http.Response, error) {
	hdr := http.Header{}
	if rangeHeader != "" {
		hdr.Set("Range", rangeHeader)
	}
	return c.do(ctx, "GetObject", http.MethodGet, c.objectURL(path, nil), nil, 0, hdr, sigv4.EmptySHA256)
}

// Delete removes path. A path that is already gone counts as deleted.
func (c *Client) Delete(ctx context.Context, path string) error {
	resp, err := c.do(ctx, "DeleteObject", http.MethodDelete, c.objectURL(path, nil), nil, 0, nil, sigv4.EmptySHA256)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

// Copy copies src to dst inside the backend bucket. hdr carries the
// metadata to store on dst (the copy uses the REPLACE directive).
func (c *Client) Copy(ctx context.Context, src, dst string, hdr http.Header) error {
	h := http.Header{}
	for k, vs := range hdr {
		h[k] = vs
	}
	h.Set("X-Amz-Copy-Source", "/"+sigv4.URIEncode(c.bucket, false)+"/"+sigv4.URIEncode(src, false))
	h.Set("X-Amz-Metadata-Directive", "REPLACE")
	resp, err := c.do(ctx, "CopyObject", http.MethodPut, c.objectURL(dst, nil), nil, 0, h, sigv4.EmptySHA256)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// S3 can answer 200 and still report an error in the body.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if bytes.Contains(raw, []byte("<Error>")) {
		return c.readError("CopyObject", &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(bytes.NewReader(raw))})
	}
	return nil
}

// ListEntry is one key in a backend listing.
type ListEntry struct {
	Key  string
	Size int64
}

// List returns one page of the backend bucket under prefix.
func (c *Client) List(ctx context.Context, prefix, token string) ([]ListEntry, string, error) {
	q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {"1000"}}
	if token != "" {
		q.Set("continuation-token", token)
	}
	u := *c.base
	prefixPath := strings.TrimRight(c.base.Path, "/")
	u.Path = prefixPath + "/" + c.bucket
	u.RawPath = sigv4.URIEncode(prefixPath, false) + "/" + sigv4.URIEncode(c.bucket, false)
	u.RawQuery = sigv4.CanonicalQuery(q)
	resp, err := c.do(ctx, "ListObjectsV2", http.MethodGet, &u, nil, 0, nil, sigv4.EmptySHA256)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var x struct {
		Contents []struct {
			Key  string `xml:"Key"`
			Size string `xml:"Size"`
		} `xml:"Contents"`
		IsTruncated           bool   `xml:"IsTruncated"`
		NextContinuationToken string `xml:"NextContinuationToken"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&x); err != nil {
		return nil, "", fmt.Errorf("backend %s: ListObjectsV2: %w", c.Name, err)
	}
	out := make([]ListEntry, 0, len(x.Contents))
	for _, e := range x.Contents {
		n, _ := strconv.ParseInt(e.Size, 10, 64)
		out = append(out, ListEntry{Key: e.Key, Size: n})
	}
	next := ""
	if x.IsTruncated {
		next = x.NextContinuationToken
	}
	return out, next, nil
}

// PresignGet returns a URL that reads path until at+expires.
func (c *Client) PresignGet(path string, at time.Time, expires time.Duration, q url.Values) string {
	return c.signer.Presign(http.MethodGet, c.objectURL(path, q), at, expires)
}

// Head returns path's headers (size, type, metadata).
func (c *Client) Head(ctx context.Context, path string) (http.Header, int64, error) {
	resp, err := c.do(ctx, "HeadObject", http.MethodHead, c.objectURL(path, nil), nil, 0, nil, sigv4.EmptySHA256)
	if err != nil {
		return nil, 0, err
	}
	resp.Body.Close()
	return resp.Header, resp.ContentLength, nil
}

// CreateMultipart starts a multipart upload of path and returns the
// backend's upload id. hdr carries the object's content type and metadata.
func (c *Client) CreateMultipart(ctx context.Context, path string, hdr http.Header) (string, error) {
	resp, err := c.do(ctx, "CreateMultipartUpload", http.MethodPost, c.objectURL(path, url.Values{"uploads": {""}}), nil, 0, hdr, sigv4.EmptySHA256)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var x struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&x); err != nil || x.UploadID == "" {
		return "", fmt.Errorf("backend %s: CreateMultipartUpload: no upload id in response (%v)", c.Name, err)
	}
	return x.UploadID, nil
}

// UploadPart sends one part and returns the ETag the backend gave it.
func (c *Client) UploadPart(ctx context.Context, path, uploadID string, n int, body io.Reader, size int64) (string, error) {
	q := url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {uploadID}}
	resp, err := c.do(ctx, "UploadPart", http.MethodPut, c.objectURL(path, q), body, size, nil, sigv4.UnsignedPayload)
	if err != nil {
		return "", err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("backend %s: UploadPart: no ETag in response", c.Name)
	}
	return etag, nil
}

// CompletedPart pairs a part number with the backend's ETag for it.
type CompletedPart struct {
	Number int
	ETag   string
}

// CompleteMultipart assembles the listed parts into the object.
func (c *Client) CompleteMultipart(ctx context.Context, path, uploadID string, parts []CompletedPart) error {
	type part struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	var req struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}
	for _, p := range parts {
		req.Parts = append(req.Parts, part{p.Number, p.ETag})
	}
	body, _ := xml.Marshal(req)
	hdr := http.Header{"Content-Type": {"application/xml"}}
	resp, err := c.do(ctx, "CompleteMultipartUpload", http.MethodPost, c.objectURL(path, url.Values{"uploadId": {uploadID}}),
		bytes.NewReader(body), int64(len(body)), hdr, sigv4.SHA256Hex(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if bytes.Contains(raw, []byte("<Error>")) {
		return c.readError("CompleteMultipartUpload", &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(bytes.NewReader(raw))})
	}
	return nil
}

// AbortMultipart discards an upload's parts. An upload the backend no longer
// knows counts as aborted.
func (c *Client) AbortMultipart(ctx context.Context, path, uploadID string) error {
	resp, err := c.do(ctx, "AbortMultipartUpload", http.MethodDelete, c.objectURL(path, url.Values{"uploadId": {uploadID}}), nil, 0, nil, sigv4.EmptySHA256)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}
