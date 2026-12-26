// Package app wires krems3's pieces together.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/heat"
	"github.com/youngjun-99/krems3/internal/jobs"
	"github.com/youngjun-99/krems3/internal/legacy"
	"github.com/youngjun-99/krems3/internal/secretbox"
	"github.com/youngjun-99/krems3/internal/store"
	"github.com/youngjun-99/krems3/internal/tier"
)

type App struct {
	Config *config.Config
	Store  *store.Store
	Budget *budget.Budget
	Fleet  *fleet.Fleet
	// Backends is the fleet as it stood when the app was built, for one-shot
	// commands such as `krems3 sync`; a running server reads Fleet.
	Backends []*gateway.Backend
	Gateway  *gateway.Server
	Jobs     *jobs.Worker
	Heat     *heat.Recorder
	Tiering  *tier.Tiering
	Drainer  *tier.Drainer
	Log      *slog.Logger
}

// New opens the database and builds every component. hc is the HTTP client
// for backends (nil for the default).
func New(ctx context.Context, cfg *config.Config, log *slog.Logger, hc *http.Client) (*App, error) {
	st, err := store.Open(ctx, cfg.Database.DSN)
	if err != nil {
		return nil, err
	}
	b := budget.New(st, nil)
	fl, err := fleet.Open(ctx, fleet.Options{
		Store: st, Budget: b, HTTPClient: hc, File: cfg.Backends,
		KeyFile: cfg.Secrets.KeyFile, KeyEnv: legacy.Getenv(secretbox.EnvKey), Logger: log,
	})
	if err != nil {
		st.Close()
		return nil, err
	}
	if len(fl.List()) == 0 {
		log.Warn("no backends yet: add one in the console before storing objects")
	}
	w := &jobs.Worker{
		Store: st, Budget: b, Clients: fl.Client, Log: log,
		Interval:     time.Duration(cfg.Jobs.Interval),
		MaxAttempts:  cfg.Jobs.MaxAttempts,
		IntentTTL:    time.Duration(cfg.Jobs.IntentTTL),
		MultipartTTL: time.Duration(cfg.Multipart.TTL),
	}
	rec := heat.New(st, max(time.Duration(cfg.Tiering.Demote.Window), time.Duration(cfg.Tiering.Promote.Window)))
	gw := gateway.New(gateway.Options{Config: cfg, Store: st, Budget: b, Fleet: fl, Logger: log, WakeJobs: w.Wake, NoteRead: rec.Note})
	mover := &tier.Mover{Store: st, Budget: b, Fleet: fl, Log: log, WakeJobs: w.Wake}
	return &App{Config: cfg, Store: st, Budget: b, Fleet: fl, Backends: fl.List(), Gateway: gw, Jobs: w, Log: log,
		Heat: rec, Tiering: tier.NewTiering(mover, cfg.Tiering), Drainer: tier.NewDrainer(mover)}, nil
}

// RunBackground starts the job worker, the usage and read-count flushers,
// tiering (when enabled) and the drainer; they stop when ctx ends (the
// flushers write a final batch first).
func (a *App) RunBackground(ctx context.Context) (wait func()) {
	var movers, flushers sync.WaitGroup
	movers.Go(func() { a.Jobs.Run(ctx) })
	movers.Go(func() { a.Drainer.Run(ctx, time.Minute) })
	if a.Config.Tiering.Enabled {
		movers.Go(func() { a.Tiering.Run(ctx) })
	}
	// The flushers outlive the movers, so a move cut short at shutdown is
	// still counted.
	flushCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	flushers.Go(func() {
		a.Budget.Run(flushCtx, 30*time.Second, func(err error) { a.Log.Error("flushing usage", "err", err) })
	})
	flushers.Go(func() {
		a.Heat.Run(flushCtx, 30*time.Second, func(err error) { a.Log.Error("flushing read counts", "err", err) })
	})
	return func() {
		movers.Wait()
		stop()
		flushers.Wait()
	}
}

func (a *App) Close() error { return a.Store.Close() }
