// Package config loads krems3's YAML configuration.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/youngjun-99/krems3/internal/legacy"
)

type Config struct {
	Listen    string    `yaml:"listen"`
	Region    string    `yaml:"region"`
	Database  Database  `yaml:"database"`
	Auth      Auth      `yaml:"auth"`
	Buckets   []string  `yaml:"buckets"`
	Backends  []Backend `yaml:"backends"`
	Jobs      Jobs      `yaml:"jobs"`
	Multipart Multipart `yaml:"multipart"`
	Redirect  Redirects `yaml:"redirect"`
	Tiering   Tiering   `yaml:"tiering"`
	Console   Console   `yaml:"console"`
	Secrets   Secrets   `yaml:"secrets"`
	Log       Log       `yaml:"log"`
}

// Secrets says where the key that seals backend secrets in the database
// lives. KREMS3_SECRET_KEY (base64, 32 bytes) takes precedence over the file.
type Secrets struct {
	KeyFile string `yaml:"key_file"` // default krems3.key in the working directory; created on first start
}

// ConsoleOff as console.listen turns the admin console off.
const ConsoleOff = "off"

// Console configures the admin console, served on its own listener.
type Console struct {
	Listen      string   `yaml:"listen"`       // default :9001; "off" disables it
	SessionIdle Duration `yaml:"session_idle"` // a session unused this long ends; default 12h
	SessionMax  Duration `yaml:"session_max"`  // a session ends this long after login regardless; default 7d
	SSO         SSO      `yaml:"sso"`          // single sign-on; off without an issuer
}

// SSO signs people in to the console through an OpenID Connect provider such
// as authentik. The provider only proves who is signing in: sessions and
// roles stay with the console, and password sign-in keeps working.
type SSO struct {
	Name         string   `yaml:"name"`          // shown on the sign-in button; default SSO
	Issuer       string   `yaml:"issuer"`        // empty turns single sign-on off
	ClientID     string   `yaml:"client_id"`     //
	ClientSecret string   `yaml:"client_secret"` //
	ConsoleURL   string   `yaml:"console_url"`   // where people open the console, e.g. https://storage.example.com
	AdminGroups  []string `yaml:"admin_groups"`  // provider groups that get the admin role
	ViewerGroups []string `yaml:"viewer_groups"` // provider groups that get the viewer role
}

// Enabled reports whether single sign-on is configured.
func (s SSO) Enabled() bool { return s.Issuer != "" }

func (s SSO) validate() error {
	if !s.Enabled() {
		return nil
	}
	if s.ClientID == "" || s.ClientSecret == "" {
		return fmt.Errorf("console.sso: client_id and client_secret are required with an issuer")
	}
	u, err := url.Parse(s.ConsoleURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || strings.Trim(u.Path, "/") != "" {
		return fmt.Errorf("console.sso.console_url: %q must be the address people open the console at, such as https://storage.example.com", s.ConsoleURL)
	}
	return nil
}

// Enabled reports whether the console should listen at all.
func (c Console) Enabled() bool { return c.Listen != ConsoleOff }

// Multipart tunes multipart uploads. S3 does not say how big one will be
// when it starts, so a backend only takes a new one while it has Reserve
// bytes free. A client can announce the total size instead, with user
// metadata krems3-size (aws s3 cp --metadata krems3-size=N, or Metadata in an
// SDK): then a backend with that much free is enough, and that much is
// reserved for the upload's parts up front.
type Multipart struct {
	Reserve Size     `yaml:"reserve"` // default 1GiB; not used for uploads that announce their size
	TTL     Duration `yaml:"ttl"`     // uploads older than this are aborted; default 7d
}

// Redirects configures GET /-/r/<bucket>/<key>, which sends readers straight
// to backends that have a redirect mode set.
type Redirects struct {
	// PublicBuckets can be read there without a signature. Every other bucket
	// needs a signed (or presigned) request, as the S3 API does.
	PublicBuckets []string `yaml:"public_buckets"`
}

// Tiering moves objects between hot and cold backends by how often they are
// read. It is off unless Enabled.
type Tiering struct {
	Enabled  bool     `yaml:"enabled"`
	Interval Duration `yaml:"interval"` // default 10m
	// RequestReserve is the fraction of a backend's monthly requests that
	// moves leave for clients; default 0.2.
	RequestReserve float64 `yaml:"request_reserve"`
	Demote         Demote  `yaml:"demote"`
	Promote        Promote `yaml:"promote"`
}

// Demote says what moves from hot to cold: objects older than MinAge read
// fewer than MaxReads times within Window. A hot backend fuller than
// HighWatermark also gives up its coldest objects until it is down to
// LowWatermark.
type Demote struct {
	MinAge        Duration `yaml:"min_age"`        // default 7d
	Window        Duration `yaml:"window"`         // default 30d
	MaxReads      int64    `yaml:"max_reads"`      // default 5
	HighWatermark float64  `yaml:"high_watermark"` // default 0.8
	LowWatermark  float64  `yaml:"low_watermark"`  // default 0.6
}

// Promote says what moves from cold to hot: objects read at least MinReads
// times within Window, while the hot backend is below the high watermark.
type Promote struct {
	Window   Duration `yaml:"window"`    // default 7d
	MinReads int64    `yaml:"min_reads"` // default 50
}

func (t *Tiering) defaults() {
	setDefault(&t.Interval, Duration(10*time.Minute))
	setDefault(&t.RequestReserve, 0.2)
	setDefault(&t.Demote.MinAge, Duration(7*24*time.Hour))
	setDefault(&t.Demote.Window, Duration(30*24*time.Hour))
	setDefault(&t.Demote.MaxReads, 5)
	setDefault(&t.Demote.HighWatermark, 0.8)
	setDefault(&t.Demote.LowWatermark, 0.6)
	setDefault(&t.Promote.Window, Duration(7*24*time.Hour))
	setDefault(&t.Promote.MinReads, 50)
}

func setDefault[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

func (t Tiering) validate() error {
	d, p := t.Demote, t.Promote
	switch {
	case t.Interval < 0 || d.MinAge < 0 || d.Window < 0 || p.Window < 0:
		return fmt.Errorf("tiering: durations must be positive")
	case t.RequestReserve < 0 || t.RequestReserve >= 1:
		return fmt.Errorf("tiering.request_reserve must be at least 0 and below 1")
	case d.MaxReads < 0 || p.MinReads < 0:
		return fmt.Errorf("tiering: max_reads and min_reads must be positive")
	case d.LowWatermark < 0 || d.LowWatermark > d.HighWatermark || d.HighWatermark > 1:
		return fmt.Errorf("tiering.demote: watermarks must satisfy 0 <= low_watermark <= high_watermark <= 1")
	case p.MinReads < d.MaxReads || p.Window > d.Window:
		// Otherwise an object could qualify for both and move back and forth.
		return fmt.Errorf("tiering: promote.min_reads must be at least demote.max_reads, and promote.window at most demote.window")
	}
	return nil
}

type Database struct {
	// DSN is empty for SQLite at ./krems3.db, "sqlite:<path>" for SQLite
	// elsewhere, or "mysql://user:pass@tcp(host:3306)/db" for MySQL.
	DSN string `yaml:"dsn"`
}

type Auth struct {
	Keys []Key `yaml:"keys"`
}

type Key struct {
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
}

type Tier string

const (
	Hot  Tier = "hot"
	Cold Tier = "cold"
)

// Backend is one bucket krems3 stores data in. Backends are managed in the
// console and kept in the database; the backends list in krems3.yaml only
// seeds an empty database.
type Backend struct {
	Name            string   `yaml:"name" json:"name"`
	Provider        string   `yaml:"provider,omitempty" json:"provider"` // r2, oci or s3 (any other S3); only the console's forms use it
	Tier            Tier     `yaml:"tier" json:"tier"`
	Endpoint        string   `yaml:"endpoint" json:"endpoint"`
	Region          string   `yaml:"region" json:"region"`
	Bucket          string   `yaml:"bucket" json:"bucket"`
	AccessKeyID     string   `yaml:"access_key_id" json:"access_key_id"`
	SecretAccessKey string   `yaml:"secret_access_key" json:"-"`
	QuotaBytes      Size     `yaml:"quota_bytes" json:"quota_bytes"`
	Unmetered       []string `yaml:"unmetered" json:"unmetered"`
	RequestPools    []Pool   `yaml:"request_pools" json:"request_pools"`
	Period          Period   `yaml:"period" json:"period"`
	Redirect        Redirect `yaml:"redirect,omitempty" json:"redirect"`
}

// Redirect modes.
const (
	RedirectPresign = "presign" // to a presigned URL of the backend's S3 endpoint
	RedirectPublic  = "public"  // to the bucket's public address, such as an R2 custom domain
)

// Redirect says how GET /-/r/ sends readers to a backend's own copy. Without
// a Mode, krems3 streams the bytes itself.
type Redirect struct {
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// TTL is how long presign hands out the same URL, so browsers can cache
	// it; each URL works for one to two TTLs. Default 1h.
	TTL Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	URL string   `yaml:"url,omitempty" json:"url,omitempty"` // public: https://img.example.com
}

func (r Redirect) validate() error {
	switch r.Mode {
	case "":
	case RedirectPresign:
		// S3 presigned URLs last 7 days at most, and one is good for two TTLs.
		if d := time.Duration(r.TTL); d < time.Minute || d > 84*time.Hour {
			return fmt.Errorf("redirect.ttl must be between 1m and 84h")
		}
	case RedirectPublic:
		u, err := url.Parse(r.URL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("redirect.url: %q must be the bucket's public address, such as https://img.example.com", r.URL)
		}
	default:
		return fmt.Errorf("redirect.mode must be presign or public")
	}
	return nil
}

// Providers the console knows how to fill in.
const (
	ProviderR2  = "r2"
	ProviderOCI = "oci"
	ProviderS3  = "s3"
)

// Pool is a monthly request allowance shared by a set of operations.
type Pool struct {
	Name  string   `yaml:"name" json:"name"`
	Ops   []string `yaml:"ops" json:"ops"` // operation names, or "*" for every metered one
	Limit int64    `yaml:"limit" json:"limit"`
}

// Period says when a backend's monthly allowances reset.
type Period struct {
	ResetDay int    `yaml:"reset_day" json:"reset_day"` // 1..28, default 1
	Timezone string `yaml:"timezone" json:"timezone"`   // IANA name, default UTC
}

type Jobs struct {
	Interval    Duration `yaml:"interval"`
	MaxAttempts int      `yaml:"max_attempts"`
	IntentTTL   Duration `yaml:"intent_ttl"`
}

type Log struct {
	Level string `yaml:"level"`
}

// Size is a byte count that accepts "9.5GiB", "10GB", "512MiB" or a number.
type Size int64

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseSize(n.Value)
	if err != nil {
		return err
	}
	*s = Size(v)
	return nil
}

var sizeRe = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)\s*([KMGT]i?B|B)?\s*$`)

func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	mult := map[string]float64{
		"": 1, "B": 1,
		"KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
	}[m[2]]
	return int64(f * mult), nil
}

// Duration accepts Go durations plus a "d" suffix for days.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML writes a duration the way Go prints one ("12h0m0s"), which
// ParseDuration reads back.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// MarshalJSON and UnmarshalJSON use the same text as YAML, for backend
// settings kept in the database.
func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote(time.Duration(d).String())), nil
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	s, err := strconv.Unquote(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %s", b)
	}
	v, err := ParseDuration(s)
	*d = Duration(v)
	return err
}

func ParseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${VAR} with the environment variable's value. A bare $
// is left alone so secrets containing one survive.
func expandEnv(s string) (string, error) {
	var missing []string
	out := envRe.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variables not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// Load reads, expands and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	text, err := expandEnv(string(raw))
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(text))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = ":9000"
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	if c.Jobs.Interval == 0 {
		c.Jobs.Interval = Duration(5 * time.Second)
	}
	if c.Jobs.MaxAttempts == 0 {
		c.Jobs.MaxAttempts = 10
	}
	if c.Multipart.Reserve == 0 {
		c.Multipart.Reserve = 1 << 30
	}
	if c.Multipart.TTL == 0 {
		c.Multipart.TTL = Duration(7 * 24 * time.Hour)
	}
	if c.Jobs.IntentTTL == 0 {
		c.Jobs.IntentTTL = Duration(24 * time.Hour)
	}
	if c.Console.Listen == "" {
		c.Console.Listen = ":9001"
	}
	if c.Console.SessionIdle == 0 {
		c.Console.SessionIdle = Duration(12 * time.Hour)
	}
	if c.Console.SessionMax == 0 {
		c.Console.SessionMax = Duration(7 * 24 * time.Hour)
	}
	if c.Console.SSO.Name == "" {
		c.Console.SSO.Name = "SSO"
	}
	if c.Secrets.KeyFile == "" {
		c.Secrets.KeyFile = legacy.File("krems3.key", "darak.key")
	}
	c.Tiering.defaults()
	for i := range c.Backends {
		c.Backends[i].Defaults()
	}
}

// Defaults fills in what a backend may leave out.
func (b *Backend) Defaults() {
	if b.Provider == "" {
		b.Provider = ProviderS3
	}
	if b.Region == "" {
		b.Region = "us-east-1"
	}
	if b.Period.ResetDay == 0 {
		b.Period.ResetDay = 1
	}
	if b.Period.Timezone == "" {
		b.Period.Timezone = "UTC"
	}
	if b.Redirect.Mode == RedirectPresign && b.Redirect.TTL == 0 {
		b.Redirect.TTL = Duration(time.Hour)
	}
	if b.Unmetered == nil {
		b.Unmetered = []string{}
	}
	if b.RequestPools == nil {
		b.RequestPools = []Pool{}
	}
}

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Ops are the operation names request pools and unmetered lists may use.
var Ops = []string{
	"PutObject", "GetObject", "HeadObject", "DeleteObject", "DeleteObjects",
	"CopyObject", "ListObjectsV2", "CreateMultipartUpload", "UploadPart",
	"CompleteMultipartUpload", "AbortMultipartUpload", "ListParts",
}

func validOp(op string) bool {
	for _, o := range Ops {
		if o == op {
			return true
		}
	}
	return false
}

func (c *Config) validate() error {
	if len(c.Auth.Keys) == 0 {
		return fmt.Errorf("auth.keys: at least one key is required")
	}
	for _, k := range c.Auth.Keys {
		if k.AccessKey == "" || k.SecretKey == "" {
			return fmt.Errorf("auth.keys: access_key and secret_key are required")
		}
	}
	if len(c.Buckets) == 0 {
		return fmt.Errorf("buckets: at least one bucket is required")
	}
	seen := map[string]bool{}
	for _, b := range c.Buckets {
		if !bucketRe.MatchString(b) {
			return fmt.Errorf("buckets: %q is not a valid bucket name", b)
		}
		if seen[b] {
			return fmt.Errorf("buckets: %q listed twice", b)
		}
		seen[b] = true
	}
	for _, b := range c.Redirect.PublicBuckets {
		if !seen[b] {
			return fmt.Errorf("redirect.public_buckets: %q is not in buckets", b)
		}
	}
	if err := c.Tiering.validate(); err != nil {
		return err
	}
	names := map[string]bool{}
	for _, b := range c.Backends {
		if names[b.Name] {
			return fmt.Errorf("backends: %q listed twice", b.Name)
		}
		names[b.Name] = true
		if err := ValidateBackend(b); err != nil {
			return err
		}
	}
	return c.Console.validate(c.Listen)
}

// backendNameRe keeps names usable in URLs, logs and the database.
var backendNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidateBackend checks one backend, as krems3.yaml and the console both
// describe them. Defaults must already be applied.
func ValidateBackend(b Backend) error {
	if !backendNameRe.MatchString(b.Name) {
		return fmt.Errorf("backend %q: the name must be 1 to 63 lowercase letters, digits, - or _", b.Name)
	}
	switch b.Provider {
	case ProviderR2, ProviderOCI, ProviderS3:
	default:
		return fmt.Errorf("backend %s: provider must be r2, oci or s3", b.Name)
	}
	if b.Tier != Hot && b.Tier != Cold {
		return fmt.Errorf("backend %s: tier must be hot or cold", b.Name)
	}
	if b.Endpoint == "" || b.Bucket == "" || b.AccessKeyID == "" || b.SecretAccessKey == "" {
		return fmt.Errorf("backend %s: endpoint, bucket, access_key_id and secret_access_key are required", b.Name)
	}
	if b.QuotaBytes <= 0 {
		return fmt.Errorf("backend %s: quota_bytes is required", b.Name)
	}
	if b.Period.ResetDay < 1 || b.Period.ResetDay > 28 {
		return fmt.Errorf("backend %s: period.reset_day must be 1..28", b.Name)
	}
	if _, err := time.LoadLocation(b.Period.Timezone); err != nil {
		return fmt.Errorf("backend %s: period.timezone: %w", b.Name, err)
	}
	if err := b.Redirect.validate(); err != nil {
		return fmt.Errorf("backend %s: %w", b.Name, err)
	}
	for _, op := range b.Unmetered {
		if !validOp(op) {
			return fmt.Errorf("backend %s: unknown operation %q in unmetered", b.Name, op)
		}
	}
	pools := map[string]bool{}
	for _, p := range b.RequestPools {
		if p.Name == "" || pools[p.Name] {
			return fmt.Errorf("backend %s: request pool names must be unique and non-empty", b.Name)
		}
		pools[p.Name] = true
		if p.Limit < 0 {
			return fmt.Errorf("backend %s: pool %s: limit must be >= 0", b.Name, p.Name)
		}
		for _, op := range p.Ops {
			if op != "*" && !validOp(op) {
				return fmt.Errorf("backend %s: pool %s: unknown operation %q", b.Name, p.Name, op)
			}
		}
	}
	return nil
}

func (c Console) validate(s3Listen string) error {
	if c.SessionIdle < 0 || c.SessionMax < 0 {
		return fmt.Errorf("console: session_idle and session_max must be positive")
	}
	if c.SessionIdle > c.SessionMax {
		return fmt.Errorf("console: session_idle (%s) is longer than session_max (%s)", time.Duration(c.SessionIdle), time.Duration(c.SessionMax))
	}
	if !c.Enabled() {
		return nil
	}
	if _, port, err := net.SplitHostPort(c.Listen); err != nil || port == "" {
		return fmt.Errorf("console.listen: %q is not host:port (or %q)", c.Listen, ConsoleOff)
	}
	if err := c.SSO.validate(); err != nil {
		return err
	}
	if c.Listen == s3Listen {
		return fmt.Errorf("console.listen: %q is already the S3 listen address", c.Listen)
	}
	return nil
}
