package console

import "testing"

func TestRedactDSN(t *testing.T) {
	for in, want := range map[string]string{
		"":                                      "",
		"sqlite:/var/lib/krems3/krems3.db":      "sqlite:/var/lib/krems3/krems3.db",
		"mysql://krems3@tcp(db:3306)/krems3":    "mysql://krems3@tcp(db:3306)/krems3",
		"mysql://krems3:pw@tcp(db:3306)/krems3": "mysql://krems3:••••••@tcp(db:3306)/krems3",
		"mysql://u:p@ss:w/rd@tcp(10.1.0.246:3306)/krems3?tls=true": "mysql://u:••••••@tcp(10.1.0.246:3306)/krems3?tls=true",
		"mysql://u:pw@unix(/run/mysqld.sock)/krems3":               "mysql://u:••••••@unix(/run/mysqld.sock)/krems3",
		"mysql://not a dsn": "mysql://••••••",
	} {
		if got := redactDSN(in); got != want {
			t.Errorf("redactDSN(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEncodeRFC5987(t *testing.T) {
	for in, want := range map[string]string{
		"cat.jpg":         "cat.jpg",
		"고양이 (1).jpg":     "%EA%B3%A0%EC%96%91%EC%9D%B4%20%281%29.jpg",
		`a"b;c\d'e%f*g,h`: "a%22b%3Bc%5Cd%27e%25f%2Ag%2Ch",
		"!#$&+-.^_`|~":    "!#$&+-.^_`|~",
	} {
		if got := encodeRFC5987(in); got != want {
			t.Errorf("encodeRFC5987(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestXMLSafe(t *testing.T) {
	for k, want := range map[string]bool{"a/b c.txt": true, "tab\tnew\nline\r": true, "고양이": true, "nul\x00": false, "ctl\x1f": false, "bad\xff": false, "￾": false} {
		if xmlSafe(k) != want {
			t.Errorf("xmlSafe(%q) != %v", k, want)
		}
	}
}
