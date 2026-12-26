package tier

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/store"
)

// What stopped a drain pass, as store.Drain.LastError keeps it. Anything else
// there is a move's own error.
const (
	BlockedNoSpace    = "no_space"
	BlockedNoRequests = "no_requests"
)

// Drainer moves everything off the backends marked as draining. A drain
// survives restarts: its mark is in the database, and each pass starts from
// what the backend still holds.
type Drainer struct {
	m      *Mover
	failed *failures
	wake   chan struct{}
}

func NewDrainer(m *Mover) *Drainer {
	return &Drainer{m: m, failed: newFailures(5 * time.Minute), wake: make(chan struct{}, 1)}
}

// Wake asks for a pass soon instead of at the next tick.
func (d *Drainer) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run makes a pass every interval until ctx ends.
func (d *Drainer) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := d.RunOnce(ctx); err != nil && ctx.Err() == nil {
			d.m.Log.Error("drain pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.wake:
		}
	}
}

// RunOnce makes one pass over every draining backend. It is not safe to call
// concurrently.
func (d *Drainer) RunOnce(ctx context.Context) error {
	if err := d.m.Fleet.RefreshDrains(ctx); err != nil {
		return err
	}
	d.failed.begin()
	for _, b := range d.m.Fleet.List() {
		if b.Draining {
			if err := d.drain(ctx, b.Config.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Drainer) draining(name string) bool {
	b := d.m.Fleet.Get(name)
	return b != nil && b.Draining
}

func (d *Drainer) drain(ctx context.Context, name string) error {
	why, err := d.moveAll(ctx, name)
	if err != nil {
		return err
	}
	drains, err := d.m.Store.Drains(ctx)
	if err != nil {
		return err
	}
	cur, ok := drains[name]
	if !ok {
		return nil // cancelled meanwhile
	}
	use, err := d.m.Store.BackendUsage(ctx, name)
	if err != nil {
		return err
	}
	state := store.DrainActive
	if !use.InUse() {
		state, why = store.DrainDone, ""
	}
	if state == cur.State && why == cur.LastError {
		return nil
	}
	if state == store.DrainDone {
		d.m.Log.Info("backend drained", "backend", name, "objects", cur.MovedObjects, "bytes", cur.MovedBytes)
	}
	return d.m.Store.SetDrainState(ctx, name, state, why)
}

// moveAll moves what it can off a backend and returns why anything stayed.
func (d *Drainer) moveAll(ctx context.Context, name string) (why string, err error) {
	d.failed.run = 0
	var bucket, key string
	for {
		// Notice a cancel from another process between pages.
		if err := d.m.Fleet.RefreshDrains(ctx); err != nil {
			return "", err
		}
		objs, err := d.m.Store.ObjectsOnAfter(ctx, name, bucket, key, 100)
		if err != nil || len(objs) == 0 {
			return why, err
		}
		for _, o := range objs {
			bucket, key = o.Bucket, o.Key
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if !d.draining(name) {
				return "", nil
			}
			if d.failed.skip(o) {
				why = cmp.Or(why, d.lastError(ctx, name))
				continue
			}
			moved, err := d.move(ctx, o)
			switch {
			case errors.Is(err, errNoRequests):
				return BlockedNoRequests, nil
			case errors.Is(err, errNoRoom):
				why = BlockedNoSpace // a smaller object may still fit
			case err != nil:
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				why = o.Bucket + "/" + o.Key + ": " + err.Error()
				d.m.Log.Warn("drain: could not move an object", "bucket", o.Bucket, "key", o.Key, "from", name, "err", err)
				if d.failed.add(o) {
					return why, nil
				}
			default:
				d.failed.run = 0
				if moved {
					if err := d.m.Store.DrainMoved(ctx, name, o.Size); err != nil {
						return "", err
					}
				}
			}
		}
	}
}

// lastError keeps the reason on record while a failed object waits its turn.
func (d *Drainer) lastError(ctx context.Context, name string) string {
	drains, err := d.m.Store.Drains(ctx)
	if err != nil {
		return ""
	}
	return drains[name].LastError
}

// move sends o to the best backend with room: its own tier first.
func (d *Drainer) move(ctx context.Context, o *store.Object) (bool, error) {
	used, err := d.m.Store.UsedBytes(ctx)
	if err != nil {
		return false, err
	}
	from := d.m.Fleet.Get(o.Backend)
	if from == nil {
		return false, nil
	}
	// No request left to read it with: no target would help.
	if d.m.Budget.Headroom(o.Backend, "GetObject") <= 0 {
		return false, errNoRequests
	}
	var targets []*fleet.Backend
	for _, b := range d.m.Fleet.List() {
		if !b.Draining {
			targets = append(targets, b)
		}
	}
	slices.SortStableFunc(targets, func(a, b *fleet.Backend) int {
		if a.Config.Tier != b.Config.Tier {
			if a.Config.Tier == from.Config.Tier {
				return -1
			}
			return 1
		}
		if a.Config.Tier == config.Hot {
			return 0 // hot backends fill in order
		}
		return cmp.Compare(d.m.room(b, used), d.m.room(a, used))
	})
	blocked := errNoRequests
	for _, dst := range targets {
		if int64(dst.Config.QuotaBytes)-used[dst.Config.Name] < o.Size {
			blocked = errNoRoom
			continue
		}
		moved, err := d.m.Move(ctx, o, dst, int64(dst.Config.QuotaBytes))
		if errors.Is(err, errNoRoom) {
			blocked = errNoRoom
			continue
		}
		if errors.Is(err, errNoRequests) {
			continue
		}
		return moved, err
	}
	return false, blocked
}
