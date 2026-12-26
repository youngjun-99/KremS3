package fleet

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/store"
)

func TestTieredOnlyWithBothTiers(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := func(name string, tier config.Tier) config.Backend {
		c := config.Backend{Name: name, Tier: tier, Endpoint: "http://127.0.0.1:1", Bucket: "b",
			AccessKeyID: "k", SecretAccessKey: "s", QuotaBytes: 1}
		c.Defaults()
		return c
	}
	for _, tc := range []struct {
		file []config.Backend
		want bool
	}{
		{nil, false},
		{[]config.Backend{b("oci-a", config.Cold), b("oci-b", config.Cold)}, false},
		{[]config.Backend{b("r2", config.Hot)}, false},
		{[]config.Backend{b("r2", config.Hot), b("oci-a", config.Cold)}, true},
	} {
		f, err := Open(ctx, Options{Store: st, Budget: budget.New(st, nil), File: tc.file, KeyFile: filepath.Join(t.TempDir(), "k")})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Tiered(); got != tc.want || len(f.List()) != len(tc.file) {
			t.Fatalf("%d backends: tiered %v, want %v", len(tc.file), got, tc.want)
		}
	}
}
