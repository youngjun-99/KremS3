package pathfmt

import (
	"testing"

	"github.com/google/uuid"
)

func TestBuildParse(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	cases := []struct{ key, want string }{
		{"photos/2024/cat.jpg", "images/photos/2024/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_cat.jpg"},
		{"cat.jpg", "images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_cat.jpg"},
		{"a/b/", "images/a/b/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_"},
		{"we_ird::name_.png", "images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_we_ird::name_.png"},
		{"", "images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_"},
	}
	for _, c := range cases {
		got := Build("images", c.key, id)
		if got != c.want {
			t.Errorf("Build(%q) = %q, want %q", c.key, got, c.want)
		}
		p, ok := Parse(got)
		if !ok || p.Bucket != "images" || p.Key != c.key || p.ID != id {
			t.Errorf("Parse(%q) = %+v, %v", got, p, ok)
		}
	}
}

func TestParseRejectsForeignPaths(t *testing.T) {
	for _, p := range []string{
		"",
		"images",
		"images/cat.jpg",
		"images/photos/not-a-uuid-at-all-not-a-uuid-at-allxx_cat.jpg",
		"images/0193A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B_cat.jpg", // not canonical form
		"images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b-cat.jpg",
	} {
		if got, ok := Parse(p); ok {
			t.Errorf("Parse(%q) = %+v, want not ok", p, got)
		}
	}
}
