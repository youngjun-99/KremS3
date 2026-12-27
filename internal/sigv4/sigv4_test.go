package sigv4

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Test vectors from the Amazon S3 SigV4 documentation.
const (
	exampleAK = "AKIAIOSFODNN7EXAMPLE"
	exampleSK = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

var exampleTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

func exampleVerifier(now time.Time) *Verifier {
	return &Verifier{
		Lookup: func(ak string) (string, bool) { return exampleSK, ak == exampleAK },
		Now:    func() time.Time { return now },
	}
}

func TestVerifyHeaderGetObjectVector(t *testing.T) {
	r := httptest.NewRequest("GET", "http://examplebucket.s3.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("X-Amz-Content-Sha256", EmptySHA256)
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	a, err := exampleVerifier(exampleTime).Verify(r, ParseQuery(r.URL.RawQuery))
	if err != nil {
		t.Fatal(err)
	}
	if a.AccessKey != exampleAK || a.Region != "us-east-1" {
		t.Fatalf("auth = %+v", a)
	}

	r.Header.Set("Range", "bytes=0-10")
	if _, err := exampleVerifier(exampleTime).Verify(r, ParseQuery(r.URL.RawQuery)); err == nil {
		t.Fatal("tampered request verified")
	}
}

func TestPresignVector(t *testing.T) {
	s := &Signer{Credentials: Credentials{exampleAK, exampleSK}, Region: "us-east-1"}
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	got := s.Presign("GET", u, exampleTime, 86400*time.Second)
	if !strings.HasSuffix(got, "X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404") {
		t.Fatalf("presigned URL = %s", got)
	}

	r := httptest.NewRequest("GET", got, nil)
	if _, err := exampleVerifier(exampleTime.Add(time.Hour)).Verify(r, ParseQuery(r.URL.RawQuery)); err != nil {
		t.Fatal(err)
	}
	if _, err := exampleVerifier(exampleTime.Add(25*time.Hour)).Verify(r, ParseQuery(r.URL.RawQuery)); err == nil {
		t.Fatal("expired URL verified")
	}
}

// A header that changes what the request does must be covered by its signature.
func TestUnsignedAmzHeadersAreRefused(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	s := &Signer{Credentials: Credentials{exampleAK, exampleSK}, Region: "us-east-1", Now: func() time.Time { return now }}
	u, _ := url.Parse("http://krems3.local/images/a.txt")
	verify := func(r *http.Request) string {
		_, err := exampleVerifier(now).Verify(r, ParseQuery(r.URL.RawQuery))
		if err == nil {
			return ""
		}
		return err.(*Error).Code
	}
	presigned := func() *http.Request { return httptest.NewRequest("PUT", s.Presign("PUT", u, now, time.Minute), nil) }
	header := func() *http.Request {
		req, _ := http.NewRequest("PUT", u.String(), nil)
		req.Header.Set("X-Amz-Meta-Note", "signed")
		s.Sign(req, EmptySHA256)
		r := httptest.NewRequest("PUT", u.String(), nil)
		r.Header = req.Header.Clone()
		return r
	}
	for name, make := range map[string]func() *http.Request{"presigned": presigned, "header": header} {
		if code := verify(make()); code != "" {
			t.Fatalf("%s: %s", name, code)
		}
		for _, h := range []string{"X-Amz-Copy-Source", "X-Amz-Metadata-Directive", "X-Amz-Meta-Krems3-Size", "x-amz-meta-raw"} {
			r := make()
			r.Header[h] = []string{"/docs/secret.txt"}
			if code := verify(r); code != "AccessDenied" {
				t.Errorf("%s with an unsigned %s: %q", name, h, code)
			}
		}
		r := make()
		r.Header.Set("User-Agent", "curl") // not ours to judge
		if code := verify(r); code != "" {
			t.Errorf("%s with a user agent: %s", name, code)
		}
	}
	r := presigned()
	r.Header.Set("X-Amz-Content-Sha256", UnsignedPayload)
	if code := verify(r); code != "" {
		t.Errorf("presigned with a payload hash header: %s", code)
	}
}

func TestChunkedVector(t *testing.T) {
	seed := "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9"
	sigs := []string{
		"ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648",
		"0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497",
		"b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9",
	}
	var body bytes.Buffer
	fmt.Fprintf(&body, "10000;chunk-signature=%s\r\n%s\r\n", sigs[0], strings.Repeat("a", 65536))
	fmt.Fprintf(&body, "400;chunk-signature=%s\r\n%s\r\n", sigs[1], strings.Repeat("a", 1024))
	fmt.Fprintf(&body, "0;chunk-signature=%s\r\n\r\n", sigs[2])
	if body.Len() != 66824 {
		t.Fatalf("body length %d", body.Len())
	}

	r := httptest.NewRequest("PUT", "http://s3.amazonaws.com/examplebucket/chunkObject.txt", bytes.NewReader(body.Bytes()))
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	r.Header.Set("X-Amz-Content-Sha256", StreamingSigned)
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("X-Amz-Decoded-Content-Length", "66560")
	r.Header.Set("Content-Length", "66824")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,Signature="+seed)

	a, err := exampleVerifier(exampleTime).Verify(r, ParseQuery(r.URL.RawQuery))
	if err != nil {
		t.Fatal(err)
	}
	cr, err := NewChunkedReader(r.Body, a)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(cr)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 66560 || strings.Trim(string(data), "a") != "" {
		t.Fatalf("decoded %d bytes", len(data))
	}

	// Flip one byte of the second chunk: the reader must refuse it.
	bad := bytes.Replace(body.Bytes(), []byte("a\r\n0;"), []byte("b\r\n0;"), 1)
	cr, _ = NewChunkedReader(bytes.NewReader(bad), a)
	if _, err := io.ReadAll(cr); err == nil {
		t.Fatal("tampered chunk accepted")
	}
}

func TestUnsignedTrailer(t *testing.T) {
	body := "5\r\nhello\r\n0\r\nx-amz-checksum-crc32:NhCmhg==\r\n\r\n"
	cr, err := NewChunkedReader(strings.NewReader(body), &Auth{PayloadHash: StreamingUnsignedTrailer})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(cr)
	if err != nil || string(data) != "hello" {
		t.Fatalf("data %q err %v", data, err)
	}
	if cr.Trailers()["x-amz-checksum-crc32"] != "NhCmhg==" {
		t.Fatalf("trailers %v", cr.Trailers())
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	s := &Signer{Credentials: Credentials{"app", "s3cr3t/+="}, Region: "auto", Now: func() time.Time { return now }}
	key := "photos/2024/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_고양이 (1)+!.jpg"
	u := &url.URL{Scheme: "http", Host: "krems3.local:9000", Path: "/images/" + key, RawPath: "/images/" + URIEncode(key, false)}
	u.RawQuery = CanonicalQuery(url.Values{"prefix": {"a b+c"}, "list-type": {"2"}})
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Header.Set("X-Amz-Meta-Note", "  two   spaces ")
	s.Sign(req, EmptySHA256)

	// Replay through a server-side request as the wire would deliver it.
	srv := httptest.NewRequest("GET", req.URL.RequestURI(), nil)
	srv.Host = req.URL.Host
	srv.Header = req.Header.Clone()
	v := &Verifier{Lookup: func(ak string) (string, bool) { return "s3cr3t/+=", ak == "app" }, Now: func() time.Time { return now }}
	if _, err := v.Verify(srv, ParseQuery(srv.URL.RawQuery)); err != nil {
		t.Fatal(err)
	}
}
