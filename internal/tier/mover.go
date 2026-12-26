// Package tier moves objects between backends: Tiering by how often they are
// read, Drainer to empty a backend before it is removed.
//
// A move copies the bytes to a new path on the target and then swaps the
// database pointer, only if the object is still the one that was copied. A
// client that overwrites or deletes it meanwhile wins, and a crash leaves
// nothing worse than a copy the stale-reservation sweep deletes.
package tier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/youngjun-99/krems3/internal/backend"
	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/pathfmt"
	"github.com/youngjun-99/krems3/internal/store"
)

const (
	// keepOld is how long the old copy outlives a move: a reader may just
	// have been redirected to it.
	keepOld = 10 * time.Minute

	maxFailures = 3 // failed moves in a row that end a pass

	maxParts = 10000
)

var (
	errNoRoom     = errors.New("no room on the target backend")
	errNoRequests = errors.New("monthly request allowance used up")
)

// Mover copies one object at a time.
type Mover struct {
	Store    *store.Store
	Budget   *budget.Budget
	Fleet    *fleet.Fleet
	Log      *slog.Logger
	WakeJobs func()

	// Objects over SinglePut are uploaded in parts of at least PartSize.
	// Zero means S3's 5 GiB limit and 512 MiB.
	SinglePut int64
	PartSize  int64
}

// Move copies o to dst and points its key there, using at most quota bytes of
// dst. moved is false without an error when a client changed the object
// meanwhile. errNoRoom and errNoRequests mean nothing was sent.
func (m *Mover) Move(ctx context.Context, o *store.Object, dst *fleet.Backend, quota int64) (moved bool, err error) {
	src := m.Fleet.Get(o.Backend)
	if src == nil {
		return false, fmt.Errorf("backend %s is not configured", o.Backend)
	}
	to := dst.Config.Name
	single := m.SinglePut
	if single == 0 {
		single = gateway.MaxObjectSize
	}
	op := "PutObject"
	if o.Size > single {
		op = "UploadPart"
	}
	if m.Budget.Headroom(o.Backend, "GetObject") <= 0 || m.Budget.Headroom(to, op) <= 0 {
		return false, errNoRequests
	}

	id := uuid.Must(uuid.NewV7())
	path := pathfmt.Build(o.Bucket, o.Key, id)
	if err := m.Store.Reserve(ctx, id.String(), to, quota, o.Size, path, "move"); err != nil {
		if errors.Is(err, store.ErrNoSpace) {
			return false, errNoRoom
		}
		return false, err
	}

	// Stalled connections must not hold up every move after this one.
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute+time.Duration(o.Size/(512<<10))*time.Second)
	defer cancel()
	sent := &counter{sum: sha256.New()}
	if op == "PutObject" {
		err = m.put(cctx, src, dst, o, path, sent)
	} else {
		err = m.putParts(cctx, src, dst, o, path, sent)
	}
	if err == nil && sent.n.Load() != o.Size {
		err = fmt.Errorf("%s accepted the copy before reading all of it", to)
	}
	if err == nil && o.SHA256 != "" && hex.EncodeToString(sent.sum.Sum(nil)) != o.SHA256 {
		err = fmt.Errorf("the copy read from %s does not match the object's SHA-256", o.Backend)
	}

	ctx = context.WithoutCancel(ctx) // what follows only settles the database
	if err != nil {
		// The target may hold the copy if everything went out and it did not
		// refuse it.
		var be *backend.Error
		release := m.Store.CancelIntent
		if sent.n.Load() == o.Size && !errors.As(err, &be) {
			release = m.Store.AbandonIntent
			defer m.WakeJobs()
		}
		if rerr := release(ctx, id.String()); rerr != nil {
			m.Log.Error("releasing a move's reservation", "backend", to, "path", path, "err", rerr)
		}
		return false, err
	}
	err = m.Store.Relocate(ctx, id.String(), o.Bucket, o.Key, o.Path, keepOld)
	if errors.Is(err, store.ErrChanged) {
		m.WakeJobs()
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m.Log.Info("moved object", "bucket", o.Bucket, "key", o.Key, "from", o.Backend, "to", to, "bytes", o.Size)
	return true, nil
}

// open starts reading o. Its bytes are counted and hashed as they pass.
func (m *Mover) open(ctx context.Context, src *fleet.Backend, o *store.Object, sent *counter) (io.Reader, func(), error) {
	if err := m.Budget.Charge(o.Backend, "GetObject", true); err != nil {
		return nil, nil, errNoRequests
	}
	resp, err := src.Client.Get(ctx, o.Path, "")
	if err != nil {
		return nil, nil, err
	}
	done := func() {
		resp.Body.Close()
		m.Budget.AddBytes(o.Backend, budget.MetricEgress, sent.n.Load())
	}
	if resp.ContentLength >= 0 && resp.ContentLength != o.Size {
		done()
		return nil, nil, fmt.Errorf("%s holds %d bytes of %s, not %d", o.Backend, resp.ContentLength, o.Path, o.Size)
	}
	return io.TeeReader(io.LimitReader(resp.Body, o.Size), sent), done, nil
}

func (m *Mover) put(ctx context.Context, src, dst *fleet.Backend, o *store.Object, path string, sent *counter) error {
	to := dst.Config.Name
	var body io.Reader
	if o.Size > 0 {
		r, done, err := m.open(ctx, src, o, sent)
		if err != nil {
			return err
		}
		defer done()
		body = r
	}
	if err := m.Budget.Charge(to, "PutObject", true); err != nil {
		return errNoRequests
	}
	if err := dst.Client.Put(ctx, path, body, o.Size, gateway.BackendHeaders(o.ContentType, o.Meta)); err != nil {
		return err
	}
	m.Budget.AddBytes(to, budget.MetricIngress, o.Size)
	return nil
}

func (m *Mover) putParts(ctx context.Context, src, dst *fleet.Backend, o *store.Object, path string, sent *counter) (err error) {
	to := dst.Config.Name
	size := m.PartSize
	if size == 0 {
		size = 512 << 20
	}
	size = max(size, (o.Size+maxParts-1)/maxParts)

	body, done, err := m.open(ctx, src, o, sent)
	if err != nil {
		return err
	}
	defer done()
	if err := m.Budget.Charge(to, "CreateMultipartUpload", true); err != nil {
		return errNoRequests
	}
	upload, err := dst.Client.CreateMultipart(ctx, path, gateway.BackendHeaders(o.ContentType, o.Meta))
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		m.Budget.Charge(to, "AbortMultipartUpload", false)
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if aerr := dst.Client.AbortMultipart(actx, path, upload); aerr != nil {
			m.Log.Warn("could not abort a move's multipart upload; its parts stay on the backend", "backend", to, "path", path, "upload", upload, "err", aerr)
		}
	}()
	var parts []backend.CompletedPart
	for left := o.Size; left > 0; {
		n := min(size, left)
		if err := m.Budget.Charge(to, "UploadPart", true); err != nil {
			return errNoRequests
		}
		etag, err := dst.Client.UploadPart(ctx, path, upload, len(parts)+1, io.LimitReader(body, n), n)
		if err != nil {
			return err
		}
		m.Budget.AddBytes(to, budget.MetricIngress, n)
		parts = append(parts, backend.CompletedPart{Number: len(parts) + 1, ETag: etag})
		left -= n
	}
	if err := m.Budget.Charge(to, "CompleteMultipartUpload", true); err != nil {
		return errNoRequests
	}
	return dst.Client.CompleteMultipart(ctx, path, upload, parts)
}

// counter hashes and counts the bytes read for a move. The HTTP transport may
// still be reading when a request returns, so sum is only safe to use once n
// has reached the object's size.
type counter struct {
	n   atomic.Int64
	sum hash.Hash
}

func (c *counter) Write(p []byte) (int, error) {
	c.sum.Write(p)
	c.n.Add(int64(len(p)))
	return len(p), nil
}

// failures remembers objects that would not move, so one broken object is
// not tried again every pass.
type failures struct {
	wait  time.Duration
	until map[string]time.Time // object path -> when to try again
	run   int                  // failures in a row
}

func newFailures(wait time.Duration) *failures {
	return &failures{wait: wait, until: map[string]time.Time{}}
}

func (f *failures) begin() {
	f.run = 0
	for p, t := range f.until {
		if time.Now().After(t) {
			delete(f.until, p)
		}
	}
}

func (f *failures) skip(o *store.Object) bool { _, ok := f.until[o.Path]; return ok }

// add records a failure and reports whether the pass should stop.
func (f *failures) add(o *store.Object) bool {
	f.until[o.Path] = time.Now().Add(f.wait)
	f.run++
	return f.run >= maxFailures
}
