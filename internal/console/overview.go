package console

import (
	"net/http"
	"strings"

	"github.com/go-sql-driver/mysql"
	"gopkg.in/yaml.v3"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
)

type poolView struct {
	Name  string `json:"name"`
	Used  int64  `json:"used"`
	Limit int64  `json:"limit"`
}

type backendView struct {
	Name         string     `json:"name"`
	Provider     string     `json:"provider"`
	Source       string     `json:"source"` // file (krems3.yaml) or console
	Tier         string     `json:"tier"`   // empty when every backend is in one tier
	Endpoint     string     `json:"endpoint"`
	Bucket       string     `json:"bucket"`
	QuotaBytes   int64      `json:"quota_bytes"`
	UsedBytes    int64      `json:"used_bytes"`
	ObjectCount  int64      `json:"object_count"`
	ObjectBytes  int64      `json:"object_bytes"`
	Period       string     `json:"period"`
	Pools        []poolView `json:"pools"`
	IngressBytes int64      `json:"ingress_bytes"`
	EgressBytes  int64      `json:"egress_bytes"`
	Drain        *drainView `json:"drain"` // null unless the backend is being emptied
}

// drainView is how far emptying a backend has come. Objects are what is left
// to move; uploads and jobs have to finish too.
type drainView struct {
	State        string `json:"state"` // draining or drained
	MovedObjects int64  `json:"moved_objects"`
	MovedBytes   int64  `json:"moved_bytes"`
	Objects      int64  `json:"objects"`
	Uploads      int64  `json:"uploads"`
	Jobs         int64  `json:"jobs"`
	LastError    string `json:"last_error"` // no_space, no_requests, or a move's error
	StartedAt    int64  `json:"started_at"`
}

type tieringView struct {
	Enabled  bool   `json:"enabled"`
	RanAt    int64  `json:"ran_at"` // 0 before the first pass
	Demoted  int    `json:"demoted"`
	Promoted int    `json:"promoted"`
	Error    string `json:"error"`
}

func (c *Console) overview(w http.ResponseWriter, r *http.Request, _ *principal) error {
	ctx := r.Context()
	used, err := c.st.UsedBytes(ctx)
	if err != nil {
		return err
	}
	objects, err := c.st.BackendObjects(ctx)
	if err != nil {
		return err
	}
	queued, dead, err := c.st.JobCounts(ctx)
	if err != nil {
		return err
	}
	uploads, uploadBytes, err := c.st.UploadTotals(ctx)
	if err != nil {
		return err
	}
	drains, err := c.st.Drains(ctx)
	if err != nil {
		return err
	}
	usage := c.budget.Snapshot()
	now := c.budget.Now() // the clock Snapshot used

	list := c.fleet.List()
	tiered := c.fleet.Tiered()
	backends := make([]backendView, 0, len(list))
	for _, fb := range list {
		b := fb.Config
		u := usage[b.Name]
		tier := ""
		if tiered {
			tier = string(b.Tier)
		}
		v := backendView{
			Name: b.Name, Provider: b.Provider, Source: string(fb.Source), Tier: tier, Endpoint: b.Endpoint, Bucket: b.Bucket,
			QuotaBytes: int64(b.QuotaBytes), UsedBytes: used[b.Name],
			ObjectCount: objects[b.Name][0], ObjectBytes: objects[b.Name][1],
			Period: c.budget.Period(b.Name, now), Pools: []poolView{},
			IngressBytes: u[budget.MetricIngress].Used, EgressBytes: u[budget.MetricEgress].Used,
		}
		for _, p := range b.RequestPools {
			v.Pools = append(v.Pools, poolView{Name: p.Name, Used: u[p.Name].Used, Limit: p.Limit})
		}
		if d, ok := drains[b.Name]; ok {
			use, err := c.st.BackendUsage(ctx, b.Name)
			if err != nil {
				return err
			}
			v.Drain = &drainView{State: d.State, MovedObjects: d.MovedObjects, MovedBytes: d.MovedBytes,
				Objects: use.Objects, Uploads: use.Uploads + use.Intents, Jobs: use.Jobs, LastError: d.LastError, StartedAt: d.StartedAt}
		}
		backends = append(backends, v)
	}

	tiering := c.tiering()
	type jobCounts struct {
		Queued int64 `json:"queued"`
		Dead   int64 `json:"dead"`
	}
	type uploadCounts struct {
		InProgress int64 `json:"in_progress"`
		Bytes      int64 `json:"bytes"`
	}
	writeJSON(w, http.StatusOK, struct {
		Version   string        `json:"version"`
		StartedAt int64         `json:"started_at"`
		Database  string        `json:"database"`
		Buckets   []string      `json:"buckets"`
		Backends  []backendView `json:"backends"`
		Jobs      jobCounts     `json:"jobs"`
		Uploads   uploadCounts  `json:"uploads"`
		Tiering   tieringView   `json:"tiering"`
	}{
		Version: c.version, StartedAt: c.started.UnixMilli(), Database: c.st.Dialect().String(),
		Buckets: append([]string{}, c.cfg.Buckets...), Backends: backends,
		Jobs: jobCounts{queued, dead}, Uploads: uploadCounts{uploads, uploadBytes},
		Tiering: tieringView{Enabled: c.cfg.Tiering.Enabled && tiered, RanAt: tiering.RanAt, Demoted: tiering.Demoted, Promoted: tiering.Promoted, Error: tiering.Error},
	})
	return nil
}

// secretMask replaces every secret in GET /api/config.
const secretMask = "••••••"

// showConfig answers with the loaded configuration (defaults applied,
// environment variables expanded) under the same keys as krems3.yaml, with
// every secret masked.
func (c *Console) showConfig(w http.ResponseWriter, r *http.Request, _ *principal) error {
	cfg := *c.cfg
	cfg.Database.DSN = redactDSN(cfg.Database.DSN)
	cfg.Auth.Keys = append([]config.Key{}, cfg.Auth.Keys...)
	for i := range cfg.Auth.Keys {
		cfg.Auth.Keys[i].SecretKey = secretMask
	}
	cfg.Backends = append([]config.Backend{}, cfg.Backends...)
	for i := range cfg.Backends {
		cfg.Backends[i].SecretAccessKey = secretMask
	}
	if cfg.Console.SSO.ClientSecret != "" {
		cfg.Console.SSO.ClientSecret = secretMask
	}
	// Going through YAML keeps krems3.yaml's key names and the Size and
	// Duration encodings.
	raw, err := yaml.Marshal(&cfg)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// redactDSN masks the password in a mysql:// DSN. SQLite DSNs hold none.
func redactDSN(dsn string) string {
	raw, ok := strings.CutPrefix(dsn, "mysql://")
	if !ok {
		return dsn
	}
	mc, err := mysql.ParseDSN(raw)
	if err != nil {
		return "mysql://" + secretMask // unparseable: say nothing about it
	}
	if mc.Passwd == "" {
		return dsn
	}
	at := strings.Index(raw, ":"+mc.Passwd+"@") // the first colon ends the user name
	if at < 0 {
		return "mysql://" + secretMask
	}
	return "mysql://" + raw[:at] + ":" + secretMask + raw[at+len(mc.Passwd)+1:]
}
