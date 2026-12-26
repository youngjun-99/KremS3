package config

import (
	"strings"
	"testing"
	"time"
)

const sample = `
listen: 127.0.0.1:9000
auth:
  keys:
    - access_key: app
      secret_key: ${KREMS3_TEST_SECRET}
buckets: [images]
backends:
  - name: r2
    tier: hot
    endpoint: https://acct.r2.cloudflarestorage.com
    region: auto
    bucket: krems3-hot
    access_key_id: k
    secret_access_key: s$cret
    quota_bytes: 9.5GiB
    unmetered: [DeleteObject]
    request_pools:
      - {name: class_b, ops: [GetObject, HeadObject], limit: 9000000}
  - name: oci-a
    tier: cold
    endpoint: https://ns.compat.objectstorage.ap-chuncheon-1.oci.customer-oci.com
    bucket: krems3-cold
    access_key_id: k
    secret_access_key: s
    quota_bytes: 10GB
    request_pools: [{name: all, ops: ["*"], limit: 45000}]
jobs:
  intent_ttl: 2d
`

func TestParse(t *testing.T) {
	t.Setenv("KREMS3_TEST_SECRET", "hunter2")
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if c.Auth.Keys[0].SecretKey != "hunter2" {
		t.Errorf("env not expanded: %q", c.Auth.Keys[0].SecretKey)
	}
	if c.Backends[0].SecretAccessKey != "s$cret" {
		t.Errorf("bare $ mangled: %q", c.Backends[0].SecretAccessKey)
	}
	if c.Backends[0].QuotaBytes != Size(9.5*(1<<30)) || c.Backends[1].QuotaBytes != 10e9 {
		t.Errorf("sizes %d %d", c.Backends[0].QuotaBytes, c.Backends[1].QuotaBytes)
	}
	if time.Duration(c.Jobs.IntentTTL) != 48*time.Hour {
		t.Errorf("intent_ttl %v", time.Duration(c.Jobs.IntentTTL))
	}
	if c.Backends[1].Region != "us-east-1" || c.Backends[1].Period.ResetDay != 1 {
		t.Errorf("defaults not applied: %+v", c.Backends[1])
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse([]byte(sample)); err == nil || !strings.Contains(err.Error(), "KREMS3_TEST_SECRET") {
		t.Errorf("missing env var: %v", err)
	}
	t.Setenv("KREMS3_TEST_SECRET", "x")
	bad := strings.Replace(sample, "[GetObject, HeadObject]", "[GetObjekt]", 1)
	if _, err := Parse([]byte(bad)); err == nil {
		t.Error("unknown op accepted")
	}
	bad = strings.Replace(sample, "listen:", "lisen:", 1)
	if _, err := Parse([]byte(bad)); err == nil {
		t.Error("unknown field accepted")
	}
}

func TestConsole(t *testing.T) {
	t.Setenv("KREMS3_TEST_SECRET", "x")
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Console.Enabled() || c.Console.Listen != ":9001" ||
		time.Duration(c.Console.SessionIdle) != 12*time.Hour || time.Duration(c.Console.SessionMax) != 7*24*time.Hour {
		t.Errorf("console defaults: %+v", c.Console)
	}

	c, err = Parse([]byte(sample + "console: {listen: off}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Console.Enabled() {
		t.Errorf("listen: off left the console on (%q)", c.Console.Listen)
	}

	c, err = Parse([]byte(sample + "console: {listen: 10.1.0.112:9001, session_idle: 30m, session_max: 1d}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Console.Listen != "10.1.0.112:9001" || time.Duration(c.Console.SessionIdle) != 30*time.Minute || time.Duration(c.Console.SessionMax) != 24*time.Hour {
		t.Errorf("console: %+v", c.Console)
	}

	for _, bad := range []string{
		"console: {listen: nowhere}\n",
		"console: {listen: 127.0.0.1:9000}\n", // the S3 address
		"console: {session_idle: 8d}\n",       // longer than session_max
		"console: {session_max: -1h}\n",
	} {
		if _, err := Parse([]byte(sample + bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTieringAndRedirects(t *testing.T) {
	t.Setenv("KREMS3_TEST_SECRET", "x")
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tiering.Enabled || c.Tiering.Demote.MaxReads != 5 || time.Duration(c.Tiering.Demote.Window) != 30*24*time.Hour || c.Tiering.Demote.HighWatermark != 0.8 {
		t.Errorf("tiering defaults %+v", c.Tiering)
	}
	for extra, want := range map[string]string{
		"tiering: {promote: {min_reads: 3}}":                "min_reads",
		"tiering: {promote: {window: 60d}}":                 "promote.window",
		"tiering: {demote: {low_watermark: 0.9}}":           "watermarks",
		"tiering: {request_reserve: 1}":                     "request_reserve",
		"redirect: {public_buckets: [nope]}":                "public_buckets",
		"tiering: {enabled: true, demote: {max_reads: 20}}": "",
	} {
		_, err := Parse([]byte(sample + extra + "\n"))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", extra, err)
		}
	}

	b := c.Backends[0]
	b.Redirect.Mode = RedirectPresign
	b.Defaults()
	if err := ValidateBackend(b); err != nil || time.Duration(b.Redirect.TTL) != time.Hour {
		t.Errorf("presign: %v %+v", err, b.Redirect)
	}
	for _, r := range []Redirect{{Mode: "x"}, {Mode: RedirectPublic}, {Mode: RedirectPresign, TTL: Duration(100 * time.Hour)}} {
		b.Redirect = r
		if ValidateBackend(b) == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}
