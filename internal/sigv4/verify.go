package sigv4

import (
	"crypto/hmac"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error is a verification failure carrying the S3 error code to answer with.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errf(code, msg string) *Error { return &Error{Code: code, Message: msg} }

// Lookup returns the secret for an access key.
type Lookup func(accessKey string) (secret string, ok bool)

// Verifier checks SigV4 signatures on incoming requests.
type Verifier struct {
	Lookup  Lookup
	MaxSkew time.Duration // 15 minutes when zero
	Now     func() time.Time
}

// Auth is a verified request's identity and the material needed to check the
// chunk signatures of an aws-chunked body.
type Auth struct {
	AccessKey   string
	AmzDate     string
	Scope       string
	Region      string
	SigningKey  []byte
	Signature   string // seed signature for chunked bodies
	PayloadHash string // x-amz-content-sha256 as sent
	Presigned   bool
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now().UTC()
	}
	return time.Now().UTC()
}

func (v *Verifier) skew() time.Duration {
	if v.MaxSkew == 0 {
		return 15 * time.Minute
	}
	return v.MaxSkew
}

// IsSigned reports whether r carries SigV4 credentials at all.
func IsSigned(r *http.Request, q url.Values) bool {
	return r.Header.Get("Authorization") != "" || q.Get("X-Amz-Algorithm") != ""
}

// Verify checks r's signature, from the Authorization header or from
// presigned query parameters. q is r's query parsed with ParseQuery.
func (v *Verifier) Verify(r *http.Request, q url.Values) (*Auth, error) {
	if q.Get("X-Amz-Algorithm") != "" {
		return v.verifyPresigned(r, q)
	}
	h := r.Header.Get("Authorization")
	if h == "" {
		return nil, errf("AccessDenied", "Anonymous access is not allowed")
	}
	return v.verifyHeader(r, q, h)
}

type credential struct {
	accessKey, date, region, service string
}

func parseCredential(s string) (credential, *Error) {
	p := strings.Split(s, "/")
	if len(p) != 5 || p[4] != "aws4_request" || p[0] == "" {
		return credential{}, errf("AuthorizationHeaderMalformed", "malformed credential "+strconv.Quote(s))
	}
	if p[3] != "s3" {
		return credential{}, errf("AuthorizationHeaderMalformed", "credential service must be s3")
	}
	return credential{p[0], p[1], p[2], p[3]}, nil
}

func (v *Verifier) verifyHeader(r *http.Request, q url.Values, h string) (*Auth, error) {
	rest, ok := strings.CutPrefix(h, Algorithm+" ")
	if !ok {
		return nil, errf("AuthorizationHeaderMalformed", "unsupported authorization type")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			fields[k] = val
		}
	}
	cred, e := parseCredential(fields["Credential"])
	if e != nil {
		return nil, e
	}
	signedHeaders := fields["SignedHeaders"]
	sig := fields["Signature"]
	if signedHeaders == "" || sig == "" {
		return nil, errf("AuthorizationHeaderMalformed", "missing SignedHeaders or Signature")
	}

	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return nil, errf("AccessDenied", "missing X-Amz-Date")
	}
	t, err := time.Parse(timeFormat, amzDate)
	if err != nil {
		return nil, errf("AccessDenied", "malformed X-Amz-Date")
	}
	if amzDate[:8] != cred.date {
		return nil, errf("SignatureDoesNotMatch", "credential date does not match X-Amz-Date")
	}
	if d := v.now().Sub(t); d > v.skew() || d < -v.skew() {
		return nil, errf("RequestTimeTooSkewed", "the difference between the request time and the server's time is too large")
	}

	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		return nil, errf("InvalidRequest", "missing x-amz-content-sha256")
	}

	secret, ok := v.Lookup(cred.accessKey)
	if !ok {
		return nil, errf("InvalidAccessKeyId", "the access key does not exist")
	}

	signed := strings.Split(signedHeaders, ";")
	if !contains(signed, "host") {
		return nil, errf("AuthorizationHeaderMalformed", "host must be signed")
	}
	if e := unsignedHeader(r, signed, false); e != nil {
		return nil, e
	}
	headers := requestHeaders(r, signed)
	sc := scope(cred.date, cred.region, cred.service)
	cr := canonicalRequest(r.Method, rawPath(r), CanonicalQuery(q), headers, signed, payload)
	key := SigningKey(secret, cred.date, cred.region, cred.service)
	want := hex.EncodeToString(hmacSHA256(key, stringToSign(amzDate, sc, cr)))
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return nil, errf("SignatureDoesNotMatch", "the request signature we calculated does not match the signature you provided")
	}
	return &Auth{
		AccessKey: cred.accessKey, AmzDate: amzDate, Scope: sc, Region: cred.region,
		SigningKey: key, Signature: sig, PayloadHash: payload,
	}, nil
}

func (v *Verifier) verifyPresigned(r *http.Request, q url.Values) (*Auth, error) {
	if q.Get("X-Amz-Algorithm") != Algorithm {
		return nil, errf("AuthorizationQueryParametersError", "unsupported X-Amz-Algorithm")
	}
	cred, e := parseCredential(q.Get("X-Amz-Credential"))
	if e != nil {
		e.Code = "AuthorizationQueryParametersError"
		return nil, e
	}
	amzDate := q.Get("X-Amz-Date")
	t, err := time.Parse(timeFormat, amzDate)
	if err != nil || amzDate[:8] != cred.date {
		return nil, errf("AuthorizationQueryParametersError", "malformed X-Amz-Date")
	}
	exp, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || exp < 1 || exp > 604800 {
		return nil, errf("AuthorizationQueryParametersError", "X-Amz-Expires must be between 1 and 604800 seconds")
	}
	now := v.now()
	if t.Sub(now) > v.skew() {
		return nil, errf("AccessDenied", "request is not yet valid")
	}
	if now.After(t.Add(time.Duration(exp) * time.Second)) {
		return nil, errf("AccessDenied", "Request has expired")
	}
	sig := q.Get("X-Amz-Signature")
	signedHeaders := q.Get("X-Amz-SignedHeaders")
	if sig == "" || signedHeaders == "" {
		return nil, errf("AuthorizationQueryParametersError", "missing X-Amz-Signature or X-Amz-SignedHeaders")
	}
	secret, ok := v.Lookup(cred.accessKey)
	if !ok {
		return nil, errf("InvalidAccessKeyId", "the access key does not exist")
	}
	payload := q.Get("X-Amz-Content-Sha256")
	if payload == "" {
		payload = UnsignedPayload
	}
	signed := strings.Split(signedHeaders, ";")
	if !contains(signed, "host") {
		return nil, errf("AuthorizationQueryParametersError", "host must be signed")
	}
	if e := unsignedHeader(r, signed, true); e != nil {
		return nil, e
	}
	headers := requestHeaders(r, signed)
	sc := scope(cred.date, cred.region, cred.service)
	cr := canonicalRequest(r.Method, rawPath(r), CanonicalQuery(q, "X-Amz-Signature"), headers, signed, payload)
	key := SigningKey(secret, cred.date, cred.region, cred.service)
	want := hex.EncodeToString(hmacSHA256(key, stringToSign(amzDate, sc, cr)))
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return nil, errf("SignatureDoesNotMatch", "the request signature we calculated does not match the signature you provided")
	}
	return &Auth{
		AccessKey: cred.accessKey, AmzDate: amzDate, Scope: sc, Region: cred.region,
		SigningKey: key, Signature: sig, PayloadHash: payload, Presigned: true,
	}, nil
}

// unsignedHeader refuses a request with an x-amz-* header its signature does
// not cover, as S3 does. Those headers change what a request does (copy
// source, metadata), so whoever holds a presigned URL or sits on the way
// could otherwise turn it into another request. The payload hash of a
// presigned request comes from its query, so the header has no effect there
// and some clients send it unsigned.
func unsignedHeader(r *http.Request, signed []string, presigned bool) *Error {
	for name := range r.Header {
		h := strings.ToLower(name)
		if !strings.HasPrefix(h, "x-amz-") || contains(signed, h) || (presigned && h == "x-amz-content-sha256") {
			continue
		}
		return errf("AccessDenied", "There were headers present in the request which were not signed: "+h)
	}
	return nil
}

// requestHeaders collects the canonical values of the signed headers.
func requestHeaders(r *http.Request, signed []string) map[string]string {
	out := make(map[string]string, len(signed))
	for _, h := range signed {
		switch h {
		case "host":
			out[h] = r.Host
		case "content-length":
			if v := r.Header.Get("Content-Length"); v != "" {
				out[h] = v
			} else {
				out[h] = strconv.FormatInt(r.ContentLength, 10)
			}
		default:
			vals := r.Header.Values(h)
			parts := make([]string, len(vals))
			for i, v := range vals {
				parts[i] = trimHeaderValue(v)
			}
			out[h] = strings.Join(parts, ",")
		}
	}
	return out
}

// rawPath is the request path exactly as the client sent it, which is what
// the client signed.
func rawPath(r *http.Request) string {
	p := r.RequestURI
	if p == "" {
		return r.URL.EscapedPath()
	}
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if !strings.HasPrefix(p, "/") {
		if u, err := url.Parse(p); err == nil {
			return u.EscapedPath()
		}
	}
	return p
}
