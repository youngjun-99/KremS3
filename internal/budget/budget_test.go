package budget

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/store"
)

func TestChargeAndFlush(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := []config.Backend{{
		Name:      "r2",
		Unmetered: []string{"DeleteObject"},
		RequestPools: []config.Pool{
			{Name: "class_a", Ops: []string{"PutObject"}, Limit: 2},
			{Name: "class_b", Ops: []string{"GetObject"}, Limit: 0},
		},
		Period: config.Period{ResetDay: 1, Timezone: "UTC"},
	}, {
		Name:         "oci-a",
		RequestPools: []config.Pool{{Name: "all", Ops: []string{"*"}, Limit: 1}},
		Period:       config.Period{ResetDay: 1, Timezone: "UTC"},
	}}
	b := New(st, cfg)
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	b.Now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if err := b.Charge("r2", "PutObject", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Charge("r2", "PutObject", true); !errors.Is(err, ErrExhausted) {
		t.Fatalf("third put: %v", err)
	}
	if err := b.Charge("r2", "PutObject", false); err != nil {
		t.Fatalf("non-refusable: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := b.Charge("r2", "GetObject", true); err != nil {
			t.Fatalf("unlimited pool refused: %v", err)
		}
	}
	b.Charge("r2", "DeleteObject", true)
	if h := b.Headroom("r2", "PutObject"); h != 0 {
		t.Errorf("headroom %v", h)
	}

	// OCI counts deletes against its single pool but never refuses them.
	b.Charge("oci-a", "DeleteObject", false)
	if err := b.Charge("oci-a", "GetObject", true); !errors.Is(err, ErrExhausted) {
		t.Fatalf("oci get after delete used the pool: %v", err)
	}

	if err := b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	b2 := New(st, cfg)
	b2.Now = b.Now
	if err := b2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	snap := b2.Snapshot()["r2"]
	if snap["class_a"].Used != 3 || snap["class_b"].Used != 5 || snap[MetricRequests].Used != 9 {
		t.Fatalf("snapshot after reload %+v", snap)
	}

	// A new cycle starts from zero.
	now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := b2.Charge("r2", "PutObject", true); err != nil {
		t.Fatalf("new period still exhausted: %v", err)
	}
}

func TestPeriod(t *testing.T) {
	b := New(nil, []config.Backend{{Name: "r2", Period: config.Period{ResetDay: 15, Timezone: "Asia/Seoul"}}})
	cases := map[time.Time]string{
		time.Date(2026, 11, 14, 14, 59, 0, 0, time.UTC): "2026-10", // 23:59 KST on the 14th
		time.Date(2026, 11, 14, 15, 0, 0, 0, time.UTC):  "2026-11", // 00:00 KST on the 15th
		time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC):     "2025-12",
	}
	for at, want := range cases {
		if got := b.Period("r2", at); got != want {
			t.Errorf("Period(%v) = %s, want %s", at, got, want)
		}
	}
}
