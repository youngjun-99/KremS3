package secretbox

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	b, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s1, _ := b.Seal("secret")
	s2, _ := b.Seal("secret")
	if s1 == s2 || !strings.HasPrefix(s1, "v1:") || strings.Contains(s1, "secret") {
		t.Fatalf("seal: %q %q", s1, s2)
	}
	if got, err := b.Open(s1); err != nil || got != "secret" {
		t.Fatalf("open: %q %v", got, err)
	}
	other, _ := New(append(make([]byte, 31), 1))
	if _, err := other.Open(s1); !errors.Is(err, ErrOpen) {
		t.Fatalf("other key opened it: %v", err)
	}
	for _, bad := range []string{"", "secret", "v1:%%%", "v1:AAAA"} {
		if _, err := b.Open(bad); !errors.Is(err, ErrOpen) {
			t.Fatalf("Open(%q) = %v", bad, err)
		}
	}
}

func TestLoadCreatesAndReusesTheKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "krems3.key")
	b1, created, err := Load("", path)
	if err != nil || !created {
		t.Fatalf("first load: created=%v err=%v", created, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	sealed, _ := b1.Seal("x")
	b2, created, err := Load("", path)
	if err != nil || created {
		t.Fatalf("second load: created=%v err=%v", created, err)
	}
	if got, err := b2.Open(sealed); err != nil || got != "x" {
		t.Fatalf("reopen: %q %v", got, err)
	}
}

func TestLoadPrefersTheEnvironment(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	path := filepath.Join(t.TempDir(), "krems3.key")
	if _, created, err := Load(key, path); err != nil || created {
		t.Fatalf("env load: %v %v", created, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a key file was written although the environment had a key")
	}
	if _, _, err := Load("short", path); err == nil {
		t.Fatal("accepted a bad key")
	}
}
