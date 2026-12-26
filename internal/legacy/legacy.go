// Package legacy keeps installations from before the rename working:
// KremS3 used to be called darak.
package legacy

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

// Getenv returns KREMS3_<rest>, or DARAK_<rest> when the new name is
// not set at all.
func Getenv(key string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	if rest, ok := strings.CutPrefix(key, "KREMS3_"); ok {
		return os.Getenv("DARAK_" + rest)
	}
	return ""
}

// File returns name, or old when only old exists. A default database or key
// file made before the rename is then still found instead of a new, empty one
// being created next to it.
func File(name, old string) string {
	if _, err := os.Stat(name); errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(old); err == nil {
			return old
		}
	}
	return name
}
