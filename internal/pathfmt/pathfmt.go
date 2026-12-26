// Package pathfmt builds and parses the paths krems3 stores objects under on a
// backend: <bucket>/<dir>/<UUIDv7>_<name>.
//
// Every write gets a fresh UUIDv7, so an overwrite or a tier move never lands
// on the bytes a reader is being served, and a path the database does not
// point at is known garbage. The UUID goes in front of the file name rather
// than the whole key so folders and file extensions survive in the backend
// console.
package pathfmt

import (
	"strings"

	"github.com/google/uuid"
)

// Sep separates the UUID from the original file name.
const Sep = "_"

// idLen is the length of a canonical UUID string.
const idLen = 36

// Overhead is how many bytes a stored path adds to bucket + "/" + key.
const Overhead = idLen + len(Sep)

// MaxKeyLen is the longest key a bucket can hold, given that a backend key may
// be at most 1024 bytes.
func MaxKeyLen(bucket string) int {
	return 1024 - (len(bucket) + 1) - Overhead
}

// Build returns the backend path for one write of key in bucket.
func Build(bucket, key string, id uuid.UUID) string {
	dir, name := split(key)
	return bucket + "/" + dir + id.String() + Sep + name
}

// Parsed is a backend path taken apart.
type Parsed struct {
	Bucket string
	Key    string
	ID     uuid.UUID
}

// Parse reverses Build. ok is false for paths krems3 did not write.
func Parse(p string) (Parsed, bool) {
	i := strings.IndexByte(p, '/')
	if i <= 0 {
		return Parsed{}, false
	}
	bucket, rest := p[:i], p[i+1:]
	dir, seg := split(rest)
	if len(seg) < idLen+len(Sep) || seg[idLen:idLen+len(Sep)] != Sep {
		return Parsed{}, false
	}
	id, err := uuid.Parse(seg[:idLen])
	if err != nil || id.String() != seg[:idLen] {
		return Parsed{}, false
	}
	return Parsed{Bucket: bucket, Key: dir + seg[idLen+len(Sep):], ID: id}, true
}

// split cuts key into its directory (with the trailing slash) and file name.
func split(key string) (dir, name string) {
	j := strings.LastIndexByte(key, '/')
	return key[:j+1], key[j+1:]
}
