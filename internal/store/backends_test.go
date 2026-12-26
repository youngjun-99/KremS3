package store

import (
	"context"
	"errors"
	"testing"
)

func TestBackendRecords(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := s.db.Exec("DELETE FROM backends"); err != nil {
				t.Fatal(err)
			}
			if list, err := s.ListBackendRecords(ctx); err != nil || len(list) != 0 {
				t.Fatalf("empty list: %v %v", list, err)
			}
			a := &BackendRecord{Name: "rec-a", Settings: `{"tier":"hot"}`, Secret: "sealed-a"}
			b := &BackendRecord{Name: "rec-b", Settings: `{"tier":"cold"}`, Secret: "sealed-b"}
			for _, r := range []*BackendRecord{a, b} {
				if err := s.CreateBackendRecord(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			if a.Position >= b.Position {
				t.Fatalf("positions %d %d", a.Position, b.Position)
			}
			if err := s.CreateBackendRecord(ctx, &BackendRecord{Name: "rec-a", Settings: "{}", Secret: "x"}); !errors.Is(err, ErrConflict) {
				t.Fatalf("duplicate: %v", err)
			}
			if used(t, s, "rec-a") != 0 {
				t.Fatal("no accounting row")
			}

			if err := s.UpdateBackendRecord(ctx, "rec-a", `{"tier":"cold"}`, ""); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetBackendRecord(ctx, "rec-a")
			if err != nil || got.Settings != `{"tier":"cold"}` || got.Secret != "sealed-a" {
				t.Fatalf("update kept the secret: %+v %v", got, err)
			}
			if err := s.UpdateBackendRecord(ctx, "rec-a", `{"tier":"cold"}`, "sealed-a2"); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.GetBackendRecord(ctx, "rec-a"); got.Secret != "sealed-a2" {
				t.Fatalf("secret not replaced: %+v", got)
			}
			if err := s.UpdateBackendRecord(ctx, "nope", "{}", ""); !errors.Is(err, ErrNotFound) {
				t.Fatalf("update missing: %v", err)
			}

			// an object on rec-b keeps it from being deleted
			put(t, s, "i1", "rec-b", "k1", 10)
			if u, err := s.BackendUsage(ctx, "rec-b"); err != nil || u.Objects != 1 || !u.InUse() {
				t.Fatalf("usage %+v %v", u, err)
			}
			if err := s.DeleteBackendRecord(ctx, "rec-b"); !errors.Is(err, ErrInUse) {
				t.Fatalf("delete in use: %v", err)
			}
			if err := s.DeleteBackendRecord(ctx, "rec-a"); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteBackendRecord(ctx, "rec-a"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("delete twice: %v", err)
			}
			list, err := s.ListBackendRecords(ctx)
			if err != nil || len(list) != 1 || list[0].Name != "rec-b" {
				t.Fatalf("after delete: %v %v", list, err)
			}
		})
	}
}
