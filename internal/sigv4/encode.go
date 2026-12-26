// Package sigv4 implements AWS Signature Version 4 for S3: signing requests
// krems3 sends to its backends, presigning URLs, and verifying the requests
// clients send to krems3, including aws-chunked streaming bodies.
package sigv4

import (
	"net/url"
	"sort"
	"strings"
)

// URIEncode applies the encoding SigV4 specifies: every byte except the
// unreserved characters A-Z a-z 0-9 - _ . ~ is percent-encoded with
// upper-case hex. A slash is kept as is unless encodeSlash is set.
func URIEncode(s string, encodeSlash bool) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// ParseQuery decodes a raw query string. Unlike url.ParseQuery it leaves '+'
// alone: SigV4 clients encode a space as %20, and a literal plus must survive
// canonicalisation unchanged.
func ParseQuery(raw string) url.Values {
	v := url.Values{}
	for raw != "" {
		var part string
		part, raw, _ = strings.Cut(raw, "&")
		if part == "" {
			continue
		}
		k, val, _ := strings.Cut(part, "=")
		dk, err := url.PathUnescape(k)
		if err != nil {
			dk = k
		}
		dv, err := url.PathUnescape(val)
		if err != nil {
			dv = val
		}
		v[dk] = append(v[dk], dv)
	}
	return v
}

// CanonicalQuery renders query parameters the way SigV4 signs them: each
// name and value encoded, pairs sorted by name then value, joined with '&'.
// Parameters named in skip are left out.
func CanonicalQuery(q url.Values, skip ...string) string {
	type pair struct{ k, v string }
	var pairs []pair
	for k, vs := range q {
		if contains(skip, k) {
			continue
		}
		ek := URIEncode(k, true)
		for _, v := range vs {
			pairs = append(pairs, pair{ek, URIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// trimHeaderValue trims a header value and collapses runs of spaces, as the
// canonical header block requires.
func trimHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "  ") {
		return v
	}
	var b strings.Builder
	space := false
	for i := 0; i < len(v); i++ {
		if v[i] == ' ' {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteByte(v[i])
	}
	return b.String()
}
