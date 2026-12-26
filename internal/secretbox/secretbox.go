// Package secretbox seals the backend secrets krems3 keeps in its database
// (AES-256-GCM), so a dump or backup of the database alone does not hand
// out storage credentials. The key lives outside the database: in
// KREMS3_SECRET_KEY, or in a key file next to krems3's data.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvKey holds a base64 key (32 bytes) that takes precedence over the file.
const EnvKey = "KREMS3_SECRET_KEY"

const prefix = "v1:"

// ErrOpen means a sealed value cannot be opened with this key.
var ErrOpen = errors.New("secretbox: cannot open the sealed value (wrong key?)")

type Box struct{ aead cipher.AEAD }

// New builds a box from a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secretbox: key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Load returns the box for envValue when it is set, else for the key in
// path, creating that file with a fresh random key (mode 0600) when it does
// not exist. created reports that a new key file was written.
func Load(envValue, path string) (box *Box, created bool, err error) {
	if v := strings.TrimSpace(envValue); v != "" {
		key, err := decodeKey(v)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", EnvKey, err)
		}
		b, err := New(key)
		return b, false, err
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		key, err := decodeKey(string(raw))
		if err != nil {
			return nil, false, fmt.Errorf("secretbox: %s: %w", path, err)
		}
		b, err := New(key)
		return b, false, err
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, false, err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, false, err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("secretbox: creating %s: %w", path, err)
	}
	_, werr := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, false, werr
	}
	b, err := New(key)
	return b, true, err
}

func decodeKey(s string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("the key is not base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("the key must decode to 32 bytes, got %d", len(key))
	}
	return key, nil
}

// Seal encrypts plain into a printable string.
func (b *Box) Seal(plain string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := b.aead.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.StdEncoding.EncodeToString(out), nil
}

// Open decrypts what Seal produced.
func (b *Box) Open(sealed string) (string, error) {
	raw, ok := strings.CutPrefix(sealed, prefix)
	if !ok {
		return "", ErrOpen
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(data) < b.aead.NonceSize() {
		return "", ErrOpen
	}
	n := b.aead.NonceSize()
	plain, err := b.aead.Open(nil, data[:n], data[n:], nil)
	if err != nil {
		return "", ErrOpen
	}
	return string(plain), nil
}
