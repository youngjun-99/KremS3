// Package budget enforces each backend's monthly request allowances before
// krems3 sends a request, so a free tier is never exceeded by accident.
//
// Counters live in memory and are flushed to the store periodically; krems3
// runs as a single instance, so memory is the source of truth between
// flushes. A crash loses at most one flush interval of counts, which is why
// limits should sit a little below the provider's real allowance.
package budget

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/store"
)

// ErrExhausted means a request pool has no allowance left this period.
var ErrExhausted = errors.New("budget: request allowance exhausted")

const (
	MetricRequests = "requests_total"
	MetricEgress   = "egress_bytes"
	MetricIngress  = "ingress_bytes"
)

type pool struct {
	name  string
	all   bool
	ops   map[string]bool
	limit int64
}

func (p pool) covers(op string) bool { return p.all || p.ops[op] }

type backendBudget struct {
	pools     []pool
	unmetered map[string]bool
	loc       *time.Location
	resetDay  int
}

// Budget tracks every backend's usage.
type Budget struct {
	st       *store.Store
	backends atomic.Pointer[map[string]*backendBudget] // swapped whole by Configure
	Now      func() time.Time

	mu       sync.Mutex
	baseline map[store.UsageKey]int64 // flushed to the store
	pending  map[store.UsageKey]int64 // not yet flushed
}

func New(st *store.Store, backends []config.Backend) *Budget {
	b := &Budget{
		st:       st,
		Now:      time.Now,
		baseline: map[store.UsageKey]int64{},
		pending:  map[store.UsageKey]int64{},
	}
	b.Configure(backends)
	return b
}

// Configure replaces the allowances, keeping every counter. Call Load after
// adding backends so their counters for this period are read in.
func (b *Budget) Configure(backends []config.Backend) {
	m := map[string]*backendBudget{}
	for _, c := range backends {
		loc, _ := time.LoadLocation(c.Period.Timezone)
		bb := &backendBudget{unmetered: map[string]bool{}, loc: loc, resetDay: c.Period.ResetDay}
		for _, op := range c.Unmetered {
			bb.unmetered[op] = true
		}
		for _, p := range c.RequestPools {
			pp := pool{name: p.Name, ops: map[string]bool{}, limit: p.Limit}
			for _, op := range p.Ops {
				if op == "*" {
					pp.all = true
				} else {
					pp.ops[op] = true
				}
			}
			bb.pools = append(bb.pools, pp)
		}
		m[c.Name] = bb
	}
	b.backends.Store(&m)
}

func (b *Budget) conf() map[string]*backendBudget { return *b.backends.Load() }

// Period returns the YYYY-MM label of the billing cycle containing t.
func (b *Budget) Period(backend string, t time.Time) string {
	bb := b.conf()[backend]
	if bb == nil {
		return t.UTC().Format("2006-01")
	}
	lt := t.In(bb.loc)
	if lt.Day() < bb.resetDay {
		lt = lt.AddDate(0, 0, -bb.resetDay) // lands in the previous month
	}
	return lt.Format("2006-01")
}

// Load reads the current period's counters from the store.
func (b *Budget) Load(ctx context.Context) error {
	periods := map[string]string{}
	now := b.Now()
	for name := range b.conf() {
		periods[name] = b.Period(name, now)
	}
	got, err := b.st.LoadUsage(ctx, periods)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, v := range got {
		b.baseline[k] = v
	}
	return nil
}

func (b *Budget) usedLocked(k store.UsageKey) int64 { return b.baseline[k] + b.pending[k] }

// Charge counts one op against backend. When refusable is set and a pool
// covering op has no allowance left, nothing is counted and ErrExhausted is
// returned. Deletes and aborts should pass refusable=false: refusing them
// would only leave garbage behind.
func (b *Budget) Charge(backend, op string, refusable bool) error {
	bb := b.conf()[backend]
	if bb == nil {
		return nil
	}
	period := b.Period(backend, b.Now())
	b.mu.Lock()
	defer b.mu.Unlock()
	metered := !bb.unmetered[op]
	if metered && refusable {
		for _, p := range bb.pools {
			if p.limit > 0 && p.covers(op) && b.usedLocked(store.UsageKey{Backend: backend, Period: period, Metric: p.name})+1 > p.limit {
				return ErrExhausted
			}
		}
	}
	b.pending[store.UsageKey{Backend: backend, Period: period, Metric: MetricRequests}]++
	if metered {
		for _, p := range bb.pools {
			if p.covers(op) {
				b.pending[store.UsageKey{Backend: backend, Period: period, Metric: p.name}]++
			}
		}
	}
	return nil
}

// AddBytes records transfer volume (MetricEgress or MetricIngress).
func (b *Budget) AddBytes(backend, metric string, n int64) {
	if n <= 0 {
		return
	}
	period := b.Period(backend, b.Now())
	b.mu.Lock()
	b.pending[store.UsageKey{Backend: backend, Period: period, Metric: metric}] += n
	b.mu.Unlock()
}

// Headroom is the smallest fraction of allowance left among the pools that
// cover op on backend: 1 when nothing limits it, 0 when exhausted.
func (b *Budget) Headroom(backend, op string) float64 {
	bb := b.conf()[backend]
	if bb == nil {
		return 1
	}
	period := b.Period(backend, b.Now())
	b.mu.Lock()
	defer b.mu.Unlock()
	h := 1.0
	for _, p := range bb.pools {
		if p.limit > 0 && p.covers(op) {
			left := float64(p.limit-b.usedLocked(store.UsageKey{Backend: backend, Period: period, Metric: p.name})) / float64(p.limit)
			if left < h {
				h = left
			}
		}
	}
	if h < 0 {
		h = 0
	}
	return h
}

// Flush writes pending counts to the store.
func (b *Budget) Flush(ctx context.Context) error {
	b.mu.Lock()
	batch := b.pending
	b.pending = map[store.UsageKey]int64{}
	b.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	if err := b.st.AddUsage(ctx, batch); err != nil {
		b.mu.Lock()
		for k, v := range batch {
			b.pending[k] += v
		}
		b.mu.Unlock()
		return err
	}
	// Re-read the stored totals: they include whatever another krems3
	// process (such as `krems3 sync`) has charged meanwhile.
	periods := map[string]string{}
	now := b.Now()
	for name := range b.conf() {
		periods[name] = b.Period(name, now)
	}
	fresh, err := b.st.LoadUsage(ctx, periods)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		for k, v := range batch {
			b.baseline[k] += v
		}
		return nil
	}
	for k := range b.baseline {
		if periods[k.Backend] == k.Period {
			delete(b.baseline, k)
		}
	}
	for k, v := range fresh {
		b.baseline[k] = v
	}
	for k, v := range batch {
		if periods[k.Backend] != k.Period {
			b.baseline[k] += v // a period that ended mid-batch
		}
	}
	return nil
}

// Usage is one counter's current value and limit (0 = unlimited).
type Usage struct {
	Used  int64
	Limit int64
}

// Snapshot returns every backend's counters for the current period.
func (b *Budget) Snapshot() map[string]map[string]Usage {
	out := map[string]map[string]Usage{}
	now := b.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, bb := range b.conf() {
		period := b.Period(name, now)
		m := map[string]Usage{}
		for _, metric := range []string{MetricRequests, MetricEgress, MetricIngress} {
			m[metric] = Usage{Used: b.usedLocked(store.UsageKey{Backend: name, Period: period, Metric: metric})}
		}
		for _, p := range bb.pools {
			m[p.name] = Usage{Used: b.usedLocked(store.UsageKey{Backend: name, Period: period, Metric: p.name}), Limit: p.limit}
		}
		out[name] = m
	}
	return out
}

// Run flushes every interval until ctx ends, then flushes once more.
func (b *Budget) Run(ctx context.Context, interval time.Duration, onErr func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := b.Flush(context.Background()); err != nil && onErr != nil {
				onErr(err)
			}
			return
		case <-t.C:
			if err := b.Flush(ctx); err != nil && onErr != nil {
				onErr(err)
			}
		}
	}
}
