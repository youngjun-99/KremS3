package console

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/youngjun-99/krems3/internal/store"
)

// A sign-in that checked the old password just before it changed must not
// leave a session behind.
func TestNoSessionForAPasswordThatHasChanged(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u := &store.ConsoleUser{Username: "eve", Role: store.RoleViewer, PasswordHash: "old"}
	if err := st.CreateConsoleUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	m := newSessions(st, time.Hour, time.Hour, time.Now, slog.Default())
	if _, _, err := m.create(ctx, u, "", "", ""); err != nil {
		t.Fatal(err)
	}
	hash := "new"
	if _, err := st.UpdateConsoleUser(ctx, u.ID, store.ConsoleUserChange{PasswordHash: &hash}); err != nil {
		t.Fatal(err)
	}
	if err := m.revokeUser(ctx, u.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.create(ctx, u, "", "", ""); !errors.Is(err, errUnauthorized) {
		t.Fatalf("create with the old password: %v", err)
	}
	if list, err := st.ListConsoleSessions(ctx, u.ID); err != nil || len(list) != 0 {
		t.Fatalf("sessions left: %v %v", list, err)
	}
}
