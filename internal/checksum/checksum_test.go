package checksum

import (
	"encoding/hex"
	"testing"
)

// Check values for "123456789" from the CRC catalogue.
func TestCheckValues(t *testing.T) {
	for alg, want := range map[string]string{
		"crc32":     "cbf43926",
		"crc32c":    "e3069283",
		"crc64nvme": "ae8b14860a799888",
	} {
		h := New(alg)
		h.Write([]byte("123456789"))
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			t.Errorf("%s = %s, want %s", alg, got, want)
		}
	}
}
