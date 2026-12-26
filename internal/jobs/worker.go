// Package jobs runs the queued backend work: deleting copies nothing points
// at any more, and reclaiming uploads that never finished.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/youngjun-99/krems3/internal/backend"
	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/store"
)

type Worker struct {
	Store        *store.Store
	Budget       *budget.Budget
	Clients      func(name string) *backend.Client // the backend's client now, nil when it is gone
	Interval     time.Duration
	MaxAttempts  int
	IntentTTL    time.Duration
	MultipartTTL time.Duration
	Log          *slog.Logger

	wake chan struct{}
}

func (w *Worker) init() {
	if w.wake == nil {
		w.wake = make(chan struct{}, 1)
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
}

// Wake asks the worker to run soon instead of at its next tick.
func (w *Worker) Wake() {
	w.init()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run processes jobs until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	w.init()
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		if _, err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.Log.Error("job pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.wake:
		}
	}
}

// Result counts what one pass did.
type Result struct {
	Done, Retried, Dead, Reclaimed, Expired int
}

func backoff(attempts int) time.Duration {
	d := 10 * time.Second << attempts
	if d > time.Hour || d <= 0 {
		d = time.Hour
	}
	return d
}

// RunOnce reclaims stale intents and runs every due job once.
func (w *Worker) RunOnce(ctx context.Context) (Result, error) {
	w.init()
	var res Result
	stale, err := w.Store.StaleIntents(ctx, time.Now().Add(-w.IntentTTL).UnixMilli(), 100)
	if err != nil {
		return res, err
	}
	for _, in := range stale {
		// A part shares its upload's final path: queueing that path for
		// deletion could remove the object once the upload completes. The
		// backend discards stray parts on complete or abort, so a part's
		// reservation is simply released (or, if it came out of a hinted
		// upload's reservation, given back to it). A multipart upload's
		// announced size is only an intent until the upload is recorded,
		// before any part can be sent; after that it lives on the upload and
		// is released when the upload completes or is aborted.
		release := w.Store.AbandonIntent
		if in.Kind == store.IntentPart || in.Kind == store.IntentUpload {
			release = w.Store.CancelIntent
		}
		if err := release(ctx, in.ID); err != nil {
			return res, err
		}
		w.Log.Warn("reclaimed an upload that never finished", "backend", in.Backend, "path", in.Path, "bytes", in.Bytes)
		res.Reclaimed++
	}
	if w.MultipartTTL > 0 {
		old, err := w.Store.StaleUploads(ctx, time.Now().Add(-w.MultipartTTL).UnixMilli(), 100)
		if err != nil {
			return res, err
		}
		for _, u := range old {
			if err := w.Store.AbortUpload(ctx, u.ID); err != nil {
				return res, err
			}
			w.Log.Warn("aborting a multipart upload nobody finished", "bucket", u.Bucket, "key", u.Key, "backend", u.Backend, "upload", u.ID)
			res.Expired++
		}
	}

	for {
		due, err := w.Store.DueJobs(ctx, 100)
		if err != nil {
			return res, err
		}
		if len(due) == 0 {
			return res, nil
		}
		progressed := false
		for _, j := range due {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			err := w.run(ctx, j)
			switch {
			case err == nil:
				done := w.Store.JobDone
				if j.Kind == store.JobAbortUpload {
					done = w.Store.FinishAbort
				}
				if err := done(ctx, j); err != nil {
					return res, err
				}
				res.Done++
				progressed = true
			case j.Attempts+1 >= w.MaxAttempts:
				if err := w.Store.JobDead(ctx, j, err.Error()); err != nil {
					return res, err
				}
				w.Log.Error("job gave up", "kind", j.Kind, "backend", j.Backend, "path", j.Path, "attempts", j.Attempts+1, "err", err)
				res.Dead++
			default:
				next := time.Now().Add(backoff(j.Attempts)).UnixMilli()
				if err := w.Store.JobRetry(ctx, j, err.Error(), next); err != nil {
					return res, err
				}
				w.Log.Warn("job failed, will retry", "kind", j.Kind, "backend", j.Backend, "path", j.Path, "attempts", j.Attempts+1, "err", err)
				res.Retried++
			}
		}
		if !progressed {
			return res, nil
		}
	}
}

type errUnknownBackend string

func (e errUnknownBackend) Error() string { return "backend " + string(e) + " is not configured" }

func (w *Worker) run(ctx context.Context, j store.Job) error {
	c := w.Clients(j.Backend)
	if c == nil {
		return errUnknownBackend(j.Backend)
	}
	switch j.Kind {
	case store.JobDelete:
		w.Budget.Charge(j.Backend, "DeleteObject", false)
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return c.Delete(cctx, j.Path)
	case store.JobAbortUpload:
		u, err := w.Store.UploadByID(ctx, j.Path)
		if errors.Is(err, store.ErrNoSuchUpload) {
			return nil
		}
		if err != nil {
			return err
		}
		w.Budget.Charge(j.Backend, "AbortMultipartUpload", false)
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return c.AbortMultipart(cctx, u.Path, u.BackendUploadID)
	}
	return errUnknownKind(j.Kind)
}

type errUnknownKind string

func (e errUnknownKind) Error() string { return "unknown job kind " + string(e) }
