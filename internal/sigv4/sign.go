package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	Algorithm = "AWS4-HMAC-SHA256"
	// UnsignedPayload is the payload hash for bodies that are not hashed.
	UnsignedPayload = "UNSIGNED-PAYLOAD"
	// EmptySHA256 is the SHA-256 of an empty body.
	EmptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	StreamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	StreamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	StreamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"

	timeFormat = "20060102T150405Z"
	dateFormat = "20060102"
)

// Credentials is one access key pair.
type Credentials struct {
	AccessKey string
	SecretKey string
}

// SigningKey derives the per-day, per-region signing key.
func SigningKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// SHA256Hex returns the lower-case hex SHA-256 of b.
func SHA256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func scope(date, region, service string) string {
	return date + "/" + region + "/" + service + "/aws4_request"
}

func stringToSign(amzDate, scope, canonicalRequest string) string {
	return Algorithm + "\n" + amzDate + "\n" + scope + "\n" + SHA256Hex([]byte(canonicalRequest))
}

// canonicalRequest assembles the canonical request. headers maps lower-case
// names to their already-joined values; signed lists the names to include.
func canonicalRequest(method, uri, query string, headers map[string]string, signed []string, payloadHash string) string {
	var b strings.Builder
	b.WriteString(method)
	b.WriteByte('\n')
	b.WriteString(uri)
	b.WriteByte('\n')
	b.WriteString(query)
	b.WriteByte('\n')
	for _, h := range signed {
		b.WriteString(h)
		b.WriteByte(':')
		b.WriteString(headers[h])
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signed, ";"))
	b.WriteByte('\n')
	b.WriteString(payloadHash)
	return b.String()
}

// Signer signs requests krems3 sends to an S3 backend.
type Signer struct {
	Credentials
	Region  string
	Service string // "s3" when empty
	// Now returns the signing time; time.Now when nil.
	Now func() time.Time
}

func (s *Signer) service() string {
	if s.Service == "" {
		return "s3"
	}
	return s.Service
}

func (s *Signer) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Sign adds x-amz-date, x-amz-content-sha256 and Authorization to req. It
// signs host, content-type, content-md5 and every x-amz-* header present.
// req.URL must already carry the exact encoded path and query that go on the
// wire (see URIEncode and CanonicalQuery).
func (s *Signer) Sign(req *http.Request, payloadHash string) {
	t := s.now()
	amzDate := t.Format(timeFormat)
	date := t.Format(dateFormat)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	headers := map[string]string{"host": hostOf(req)}
	signed := []string{"host"}
	for name, vals := range req.Header {
		l := strings.ToLower(name)
		if l == "content-type" || l == "content-md5" || strings.HasPrefix(l, "x-amz-") {
			parts := make([]string, len(vals))
			for i, v := range vals {
				parts[i] = trimHeaderValue(v)
			}
			headers[l] = strings.Join(parts, ",")
			signed = append(signed, l)
		}
	}
	sort.Strings(signed)

	sc := scope(date, s.Region, s.service())
	cr := canonicalRequest(req.Method, req.URL.EscapedPath(), CanonicalQuery(ParseQuery(req.URL.RawQuery)), headers, signed, payloadHash)
	key := SigningKey(s.SecretKey, date, s.Region, s.service())
	sig := hex.EncodeToString(hmacSHA256(key, stringToSign(amzDate, sc, cr)))
	req.Header.Set("Authorization", Algorithm+" Credential="+s.AccessKey+"/"+sc+", SignedHeaders="+strings.Join(signed, ";")+", Signature="+sig)
}

// Presign returns a presigned URL for method on u (whose path must already be
// encoded in u.RawPath or be free of characters needing it). The signing time
// is at, so callers can pin it to a window and hand out the same URL for the
// whole window.
func (s *Signer) Presign(method string, u *url.URL, at time.Time, expires time.Duration) string {
	t := at.UTC()
	amzDate := t.Format(timeFormat)
	date := t.Format(dateFormat)
	sc := scope(date, s.Region, s.service())

	q := ParseQuery(u.RawQuery)
	q.Set("X-Amz-Algorithm", Algorithm)
	q.Set("X-Amz-Credential", s.AccessKey+"/"+sc)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", "host")

	query := CanonicalQuery(q)
	cr := canonicalRequest(method, u.EscapedPath(), query, map[string]string{"host": u.Host}, []string{"host"}, UnsignedPayload)
	key := SigningKey(s.SecretKey, date, s.Region, s.service())
	sig := hex.EncodeToString(hmacSHA256(key, stringToSign(amzDate, sc, cr)))

	out := *u
	out.RawQuery = query + "&X-Amz-Signature=" + sig
	return out.String()
}

func hostOf(req *http.Request) string {
	if req.Host != "" {
		return req.Host
	}
	return req.URL.Host
}
