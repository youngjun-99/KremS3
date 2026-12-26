package gateway

import (
	"net/http"
	"testing"
)

// Clients set up before the rename still announce sizes as darak-size.
func TestSizeHintAcceptsBothNames(t *testing.T) {
	for _, name := range []string{"X-Amz-Meta-Krems3-Size", "X-Amz-Meta-Darak-Size"} {
		h := http.Header{name: {"42"}, "X-Amz-Meta-Owner": {"yj"}}
		if n, ok, err := sizeHint(h); n != 42 || !ok || err != nil {
			t.Errorf("%s: %d %v %v", name, n, ok, err)
		}
		if _, meta, err := metaFromHeaders(h); err != nil || len(meta) != 1 {
			t.Errorf("%s: stored metadata %v %v", name, meta, err)
		}
		if _, _, err := sizeHint(http.Header{name: {"x"}}); err == nil {
			t.Errorf("%s: a bad size was accepted", name)
		}
	}
}
