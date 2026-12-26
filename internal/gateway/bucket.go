package gateway

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/youngjun-99/krems3/internal/store"
)

type owner struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName"`
}

var krems3Owner = &owner{ID: "krems3", DisplayName: "krems3"}

func s3Time(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func (s *Server) listBuckets(w http.ResponseWriter) error {
	type bucket struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	var out struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Xmlns   string   `xml:"xmlns,attr"`
		Owner   *owner   `xml:"Owner"`
		Buckets []bucket `xml:"Buckets>Bucket"`
	}
	out.Xmlns, out.Owner = xmlns, krems3Owner
	for _, b := range s.cfg.Buckets {
		out.Buckets = append(out.Buckets, bucket{Name: b, CreationDate: s3Time(s.started.UnixMilli())})
	}
	writeXML(w, 200, out)
	return nil
}

func (s *Server) bucketLocation(w http.ResponseWriter) error {
	region := s.cfg.Region
	if region == "us-east-1" {
		region = ""
	}
	writeXML(w, 200, struct {
		XMLName xml.Name `xml:"LocationConstraint"`
		Xmlns   string   `xml:"xmlns,attr"`
		Value   string   `xml:",chardata"`
	}{Xmlns: xmlns, Value: region})
	return nil
}

type versioningConfiguration struct {
	XMLName xml.Name `xml:"VersioningConfiguration"`
	Xmlns   string   `xml:"xmlns,attr"`
}

type listEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
	Owner        *owner `xml:"Owner,omitempty"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type listResult struct {
	XMLName               xml.Name       `xml:"ListBucketResult"`
	Xmlns                 string         `xml:"xmlns,attr"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	Marker                *string        `xml:"Marker,omitempty"`
	NextMarker            string         `xml:"NextMarker,omitempty"`
	StartAfter            string         `xml:"StartAfter,omitempty"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
	KeyCount              *int           `xml:"KeyCount,omitempty"`
	MaxKeys               int            `xml:"MaxKeys"`
	Delimiter             string         `xml:"Delimiter,omitempty"`
	EncodingType          string         `xml:"EncodingType,omitempty"`
	IsTruncated           bool           `xml:"IsTruncated"`
	Contents              []listEntry    `xml:"Contents"`
	CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
}

// listing is one page of keys and common prefixes.
type listing struct {
	objects   []*store.Object
	prefixes  []string
	truncated bool
	last      string // last key or common prefix emitted
}

const listBatch = 1000

// collect walks keys in byte order from marker, folding keys that contain
// delim after prefix into common prefixes, until maxKeys entries are found.
// It answers entirely from the database: listing costs backends nothing.
func (s *Server) collect(ctx context.Context, bucket, prefix, delim, marker string, maxKeys int) (*listing, error) {
	res := &listing{}
	start, inclusive := marker, false
	if isCommonPrefix(marker, prefix, delim) {
		// The marker is a common prefix we already returned: skip all of it.
		end, ok := store.PrefixEnd(marker)
		if !ok {
			return res, nil
		}
		start, inclusive = end, true
	}
	count := 0
	for {
		batch, err := s.st.List(ctx, store.ListOptions{Bucket: bucket, Prefix: prefix, Start: start, Inclusive: inclusive, Limit: listBatch})
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			return res, nil
		}
		requery := false
		for _, o := range batch {
			if count == maxKeys {
				res.truncated = true
				return res, nil
			}
			if delim != "" {
				if i := strings.Index(o.Key[len(prefix):], delim); i >= 0 {
					cp := o.Key[:len(prefix)+i+len(delim)]
					res.prefixes = append(res.prefixes, cp)
					res.last = cp
					count++
					end, ok := store.PrefixEnd(cp)
					if !ok {
						return res, nil
					}
					start, inclusive, requery = end, true, true
					break
				}
			}
			res.objects = append(res.objects, o)
			res.last = o.Key
			count++
			start, inclusive = o.Key, false
		}
		if !requery && len(batch) < listBatch {
			return res, nil
		}
	}
}

// isCommonPrefix reports whether marker is exactly a common prefix for this
// prefix and delimiter, i.e. its first delimiter after prefix ends it.
func isCommonPrefix(marker, prefix, delim string) bool {
	if delim == "" || !strings.HasPrefix(marker, prefix) {
		return false
	}
	rest := marker[len(prefix):]
	i := strings.Index(rest, delim)
	return i >= 0 && i+len(delim) == len(rest)
}

func (s *Server) listObjects(ctx context.Context, w http.ResponseWriter, q url.Values, bucket string, v2 bool) error {
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	maxKeys := 1000
	if v := q.Get("max-keys"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return errorf(400, "InvalidArgument", "max-keys must be a non-negative integer")
		}
		if n < maxKeys {
			maxKeys = n
		}
	}
	enc := q.Get("encoding-type")
	if enc != "" && enc != "url" {
		return errorf(400, "InvalidArgument", "Invalid Encoding Method specified in Request")
	}
	encode := func(s string) string {
		if enc != "url" {
			return s
		}
		return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/")
	}

	var marker, token string
	if v2 {
		token = q.Get("continuation-token")
		if token != "" {
			raw, err := base64.RawURLEncoding.DecodeString(token)
			if err != nil {
				return errorf(400, "InvalidArgument", "The continuation token provided is incorrect")
			}
			marker = string(raw)
		} else {
			marker = q.Get("start-after")
		}
	} else {
		marker = q.Get("marker")
	}

	var page *listing
	if maxKeys == 0 {
		page = &listing{}
	} else {
		var err error
		if page, err = s.collect(ctx, bucket, prefix, delim, marker, maxKeys); err != nil {
			return err
		}
	}

	out := listResult{
		Xmlns: xmlns, Name: bucket, Prefix: encode(prefix), MaxKeys: maxKeys,
		Delimiter: encode(delim), EncodingType: enc, IsTruncated: page.truncated,
	}
	for _, o := range page.objects {
		e := listEntry{Key: encode(o.Key), LastModified: s3Time(o.UpdatedAt), ETag: `"` + o.ETag + `"`, Size: o.Size, StorageClass: "STANDARD"}
		if !v2 || q.Get("fetch-owner") == "true" {
			e.Owner = krems3Owner
		}
		out.Contents = append(out.Contents, e)
	}
	for _, p := range page.prefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{Prefix: encode(p)})
	}
	if v2 {
		n := len(page.objects) + len(page.prefixes)
		out.KeyCount = &n
		out.ContinuationToken = token
		out.StartAfter = encode(q.Get("start-after"))
		if page.truncated {
			out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(page.last))
		}
	} else {
		m := encode(marker)
		out.Marker = &m
		if page.truncated && delim != "" {
			out.NextMarker = encode(page.last)
		}
	}
	writeXML(w, 200, out)
	return nil
}
