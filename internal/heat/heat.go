// Package heat counts object reads. Counts gather in memory and are written
// in batches, so a read costs no database work of its own; a crash loses at
// most one interval of them.
package heat

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/youngjun-99/krems3/internal/store"
)

const (
	batch   = 200     // objects per transaction
	maxHeld = 100_000 // objects held while the database is unreachable; reads of further ones go uncounted
)

type id struct {
	bucket, key string
	day         int64
}

type count struct{ n, last int64 }

type Recorder struct {
	st   *store.Store
	keep time.Duration
	Now  func() time.Time

	mu     sync.Mutex
	held   map[id]count
	pruned int64 // the day old counts were last pruned
}

// New returns a Recorder that forgets counts older than keep.
func New(st *store.Store, keep time.Duration) *Recorder {
	return &Recorder{st: st, keep: keep, Now: time.Now, held: map[id]count{}}
}

// Note counts one read of bucket/key.
func (r *Recorder) Note(bucket, key string) {
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addLocked(id{bucket, key, store.Day(now)}, count{1, now.UnixMilli()})
}

func (r *Recorder) addLocked(k id, c count) {
	cur, ok := r.held[k]
	if !ok && len(r.held) >= maxHeld {
		return
	}
	r.held[k] = count{cur.n + c.n, max(cur.last, c.last)}
}

// Flush writes what has gathered. Batches that fail are kept for next time.
func (r *Recorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	held := r.held
	r.held = map[id]count{}
	r.mu.Unlock()

	reads := make([]store.Read, 0, len(held))
	for k, c := range held {
		reads = append(reads, store.Read{Bucket: k.bucket, Key: k.key, Day: k.day, Count: c.n, LastAt: c.last})
	}
	slices.SortFunc(reads, func(a, b store.Read) int {
		return cmp.Or(cmp.Compare(a.Bucket, b.Bucket), cmp.Compare(a.Key, b.Key), cmp.Compare(a.Day, b.Day))
	})
	var failed error
	for part := range slices.Chunk(reads, batch) {
		if err := r.st.AddReads(ctx, part); err != nil {
			failed = err
			r.mu.Lock()
			for _, rd := range part {
				r.addLocked(id{rd.Bucket, rd.Key, rd.Day}, count{rd.Count, rd.LastAt})
			}
			r.mu.Unlock()
		}
	}
	if failed != nil {
		return failed
	}
	if today := store.Day(r.Now()); today != r.pruned {
		if err := r.st.PruneReads(ctx, store.Day(r.Now().Add(-r.keep))); err != nil {
			return err
		}
		r.pruned = today
	}
	return nil
}

// Run flushes every interval until ctx ends, then flushes once more.
func (r *Recorder) Run(ctx context.Context, interval time.Duration, onErr func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := r.Flush(context.WithoutCancel(ctx)); err != nil {
				onErr(err)
			}
			return
		case <-t.C:
			if err := r.Flush(ctx); err != nil {
				onErr(err)
			}
		}
	}
}
