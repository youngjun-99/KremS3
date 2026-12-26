package legacy

import (
	"os"
	"testing"
)

func TestGetenv(t *testing.T) {
	t.Setenv("DARAK_SECRET_KEY", "old")
	if got := Getenv("KREMS3_SECRET_KEY"); got != "old" {
		t.Errorf("fallback = %q, want old", got)
	}
	t.Setenv("KREMS3_SECRET_KEY", "new")
	if got := Getenv("KREMS3_SECRET_KEY"); got != "new" {
		t.Errorf("got %q, want new", got)
	}
}

func TestFile(t *testing.T) {
	t.Chdir(t.TempDir())
	if got := File("new.db", "old.db"); got != "new.db" {
		t.Errorf("neither exists: %q", got)
	}
	if err := os.WriteFile("old.db", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := File("new.db", "old.db"); got != "old.db" {
		t.Errorf("only the old one exists: %q", got)
	}
	if err := os.WriteFile("new.db", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := File("new.db", "old.db"); got != "new.db" {
		t.Errorf("both exist: %q", got)
	}
}
