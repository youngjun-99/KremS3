package tier

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/store"
)

const maxPerPass = 500 // objects considered per backend and direction in one pass

// Tiering demotes objects that are no longer read and promotes ones that are.
type Tiering struct {
	m   *Mover
	cfg config.Tiering
	Now func() time.Time

	failed *failures

	mu   sync.Mutex
	last Status
}

// Status is what the latest pass did.
type Status struct {
	RanAt    int64 // unix ms; 0 before the first pass
	Demoted  int
	Promoted int
	Error    string
}

func NewTiering(m *Mover, cfg config.Tiering) *Tiering {
	return &Tiering{m: m, cfg: cfg, Now: time.Now, failed: newFailures(6 * time.Hour)}
}

// Status returns the latest pass's result.
func (t *Tiering) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

// Run makes a pass every interval until ctx ends.
func (t *Tiering) Run(ctx context.Context) {
	tick := time.NewTicker(time.Duration(t.cfg.Interval))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if st, err := t.RunOnce(ctx); err != nil && ctx.Err() == nil {
			t.m.Log.Error("tiering pass failed", "err", err)
		} else if st.Demoted+st.Promoted > 0 {
			t.m.Log.Info("tiering pass", "demoted", st.Demoted, "promoted", st.Promoted)
		}
	}
}

// RunOnce demotes, then promotes. It is not safe to call concurrently.
func (t *Tiering) RunOnce(ctx context.Context) (Status, error) {
	st := Status{RanAt: t.Now().UnixMilli()}
	t.failed.begin()
	err := t.demote(ctx, &st)
	if err == nil {
		err = t.promote(ctx, &st)
	}
	if err != nil {
		st.Error = err.Error()
	}
	t.mu.Lock()
	t.last = st
	t.mu.Unlock()
	return st, err
}

func (t *Tiering) backends(tier config.Tier) []*fleet.Backend {
	var out []*fleet.Backend
	for _, b := range t.m.Fleet.List() {
		if b.Config.Tier == tier && !b.Draining {
			out = append(out, b)
		}
	}
	return out
}

func quotaShare(b *fleet.Backend, share float64) int64 {
	return int64(float64(b.Config.QuotaBytes) * share)
}

// spare reports whether moves may still spend op requests on backend.
func (t *Tiering) spare(backend, op string) bool {
	return t.m.Budget.Headroom(backend, op) > t.cfg.RequestReserve
}

func (t *Tiering) demote(ctx context.Context, st *Status) error {
	if len(t.backends(config.Cold)) == 0 {
		return nil
	}
	now, d := t.Now(), t.cfg.Demote
	filter := store.ColdFilter{
		CreatedBefore: now.Add(-time.Duration(d.MinAge)).UnixMilli(),
		SinceDay:      store.Day(now.Add(-time.Duration(d.Window))),
		MaxReads:      d.MaxReads,
		HotSince:      store.Day(now.Add(-time.Duration(t.cfg.Promote.Window))),
		HotReads:      t.cfg.Promote.MinReads,
	}
	for _, b := range t.backends(config.Hot) {
		name := b.Config.Name
		if err := t.demoteFrom(ctx, name, filter, math.MaxInt64, st); err != nil {
			return err
		}

		// Copies waiting to be deleted are as good as gone: counting them
		// would demote more than needed.
		used, err := t.m.Store.UsedBytes(ctx)
		if err != nil {
			return err
		}
		pending, err := t.m.Store.PendingDeleteBytes(ctx, name)
		if err != nil {
			return err
		}
		if held := used[name] - pending; held > quotaShare(b, d.HighWatermark) {
			coldest := filter
			coldest.CreatedBefore, coldest.MaxReads = now.UnixMilli()+1, math.MaxInt64
			if err := t.demoteFrom(ctx, name, coldest, held-quotaShare(b, d.LowWatermark), st); err != nil {
				return err
			}
		}
	}
	return nil
}

// demoteFrom moves matching objects off a hot backend until want bytes have
// moved, nothing more fits, or the request allowance runs low.
func (t *Tiering) demoteFrom(ctx context.Context, name string, f store.ColdFilter, want int64, st *Status) error {
	objs, err := t.m.Store.ColdObjects(ctx, name, f, maxPerPass)
	if err != nil {
		return err
	}
	var freed int64
	for _, o := range objs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if freed >= want || !t.spare(name, "GetObject") {
			return nil
		}
		if t.failed.skip(o) {
			continue
		}
		targets, err := t.coldTargets(ctx)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		for _, dst := range targets {
			moved, err := t.m.Move(ctx, o, dst, int64(dst.Config.QuotaBytes))
			if errors.Is(err, errNoRoom) || errors.Is(err, errNoRequests) {
				continue
			}
			if err != nil {
				if stop := t.fail(ctx, o, dst, err); stop {
					return err
				}
				break
			}
			t.failed.run = 0
			if moved {
				freed += o.Size
				st.Demoted++
			}
			break
		}
	}
	return nil
}

// coldTargets orders the cold backends that can still take moves by what is
// scarcer on each: free space or requests left.
func (t *Tiering) coldTargets(ctx context.Context) ([]*fleet.Backend, error) {
	used, err := t.m.Store.UsedBytes(ctx)
	if err != nil {
		return nil, err
	}
	var out []*fleet.Backend
	for _, b := range t.backends(config.Cold) {
		if t.spare(b.Config.Name, "PutObject") {
			out = append(out, b)
		}
	}
	slices.SortStableFunc(out, func(a, b *fleet.Backend) int {
		return cmp.Compare(t.m.room(b, used), t.m.room(a, used))
	})
	return out, nil
}

// room is the smaller of the fractions of space and of requests left on b.
func (m *Mover) room(b *fleet.Backend, used map[string]int64) float64 {
	quota := float64(b.Config.QuotaBytes)
	return min((quota-float64(used[b.Config.Name]))/quota, m.Budget.Headroom(b.Config.Name, "PutObject"))
}

func (t *Tiering) promote(ctx context.Context, st *Status) error {
	if len(t.backends(config.Hot)) == 0 {
		return nil
	}
	since := store.Day(t.Now().Add(-time.Duration(t.cfg.Promote.Window)))
	for _, b := range t.backends(config.Cold) {
		objs, err := t.m.Store.HotObjects(ctx, b.Config.Name, since, t.cfg.Promote.MinReads, maxPerPass)
		if err != nil {
			return err
		}
	objects:
		for _, o := range objs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if t.failed.skip(o) {
				continue
			}
			// The source's request reserve is not kept here: one read now
			// saves the many this object would cost it.
			for _, dst := range t.backends(config.Hot) {
				if !t.spare(dst.Config.Name, "PutObject") {
					continue
				}
				moved, err := t.m.Move(ctx, o, dst, quotaShare(dst, t.cfg.Demote.HighWatermark))
				if errors.Is(err, errNoRoom) || errors.Is(err, errNoRequests) {
					continue
				}
				if err != nil {
					if stop := t.fail(ctx, o, dst, err); stop {
						return err
					}
					continue objects
				}
				t.failed.run = 0
				if moved {
					st.Promoted++
				}
				continue objects
			}
		}
	}
	return nil
}

func (t *Tiering) fail(ctx context.Context, o *store.Object, dst *fleet.Backend, err error) (stop bool) {
	if ctx.Err() != nil {
		return true
	}
	t.m.Log.Warn("tiering: could not move an object", "bucket", o.Bucket, "key", o.Key, "from", o.Backend, "to", dst.Config.Name, "err", err)
	return t.failed.add(o)
}
