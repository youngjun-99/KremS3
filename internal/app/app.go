// Package app wires krems3's pieces together.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/jobs"
	"github.com/youngjun-99/krems3/internal/legacy"
	"github.com/youngjun-99/krems3/internal/secretbox"
	"github.com/youngjun-99/krems3/internal/store"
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
	gw := gateway.New(gateway.Options{Config: cfg, Store: st, Budget: b, Fleet: fl, Logger: log, WakeJobs: w.Wake})
	return &App{Config: cfg, Store: st, Budget: b, Fleet: fl, Backends: fl.List(), Gateway: gw, Jobs: w, Log: log}, nil
}

// RunBackground starts the job worker and the usage flusher; they stop when
// ctx ends (the flusher writes a final batch first).
func (a *App) RunBackground(ctx context.Context) (wait func()) {
	done := make(chan struct{}, 2)
	go func() { a.Jobs.Run(ctx); done <- struct{}{} }()
	go func() {
		a.Budget.Run(ctx, 30*time.Second, func(err error) { a.Log.Error("flushing usage", "err", err) })
		done <- struct{}{}
	}()
	return func() { <-done; <-done }
}

func (a *App) Close() error { return a.Store.Close() }
