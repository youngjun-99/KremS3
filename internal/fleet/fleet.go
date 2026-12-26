// Package fleet is the set of backends krems3 stores data in, as it stands
// right now. Backends listed in krems3.yaml are fixed by the file; backends
// added in the console live in the database (their secret sealed with
// secretbox) and can be changed while krems3 runs. Every change rebuilds the
// clients and the request allowances and swaps the whole set at once, so a
// request in flight keeps the client it started with.
package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/youngjun-99/krems3/internal/backend"
	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/secretbox"
	"github.com/youngjun-99/krems3/internal/store"
)

// Source says who owns a backend's settings.
type Source string

const (
	FromFile    Source = "file"    // krems3.yaml; read-only in the console
	FromConsole Source = "console" // the database; editable in the console
)

var (
	// ErrFileManaged refuses a change to a backend krems3.yaml defines.
	ErrFileManaged = errors.New("fleet: this backend is defined in krems3.yaml")
	// ErrExists refuses a second backend with a name already in use.
	ErrExists = errors.New("fleet: a backend with this name exists")
	// ErrNowhereToGo refuses to empty the only backend that takes new objects.
	ErrNowhereToGo = errors.New("fleet: no other backend takes new objects")
)

// CheckError is a backend that did not answer a probe the way a reachable,
// writable bucket with these credentials would.
type CheckError struct{ Err error }

func (e *CheckError) Error() string { return "fleet: connection check failed: " + e.Err.Error() }
func (e *CheckError) Unwrap() error { return e.Err }

// InvalidError is a backend description that does not hold together
// (a missing field, a bad name, an endpoint that is not a URL).
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

func validate(c config.Backend) error {
	if err := config.ValidateBackend(c); err != nil {
		return &InvalidError{err}
	}
	if _, err := backend.New(c, nil); err != nil {
		return &InvalidError{err}
	}
	return nil
}

// Backend pairs a backend's settings with its client.
type Backend struct {
	Config config.Backend
	Client *backend.Client
	Source Source
	// Draining backends are being emptied: they serve what they hold and get
	// nothing new.
	Draining bool
}

type state struct {
	list   []*Backend
	byName map[string]*Backend
}

type Options struct {
	Store      *store.Store
	Budget     *budget.Budget
	HTTPClient *http.Client     // backend.DefaultHTTPClient when nil
	File       []config.Backend // krems3.yaml's backends, defaults applied
	KeyFile    string           // where the sealing key lives (config.Secrets.KeyFile)
	KeyEnv     string           // KREMS3_SECRET_KEY's value; wins over KeyFile
	Logger     *slog.Logger
}

type Fleet struct {
	o   Options
	cur atomic.Pointer[state]

	mu  sync.Mutex // one change at a time
	box *secretbox.Box
}

// Open loads the database's backends next to the file's and builds them.
func Open(ctx context.Context, o Options) (*Fleet, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	f := &Fleet{o: o}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.reloadLocked(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// List returns the backends in placement order: the file's, then the
// console's in the order they were added.
func (f *Fleet) List() []*Backend { return append([]*Backend(nil), f.cur.Load().list...) }

// Get returns the named backend or nil.
func (f *Fleet) Get(name string) *Backend { return f.cur.Load().byName[name] }

// Client returns the named backend's client or nil.
func (f *Fleet) Client(name string) *backend.Client {
	if b := f.Get(name); b != nil {
		return b.Client
	}
	return nil
}

// Tiered reports whether there are both hot and cold backends. With only
// one tier there is nothing to move between, and the console shows none.
func (f *Fleet) Tiered() bool {
	var hot, cold bool
	for _, b := range f.cur.Load().list {
		if b.Config.Tier == config.Hot {
			hot = true
		} else {
			cold = true
		}
	}
	return hot && cold
}

// Configs returns every backend's settings, secrets included.
func (f *Fleet) Configs() []config.Backend {
	list := f.cur.Load().list
	out := make([]config.Backend, len(list))
	for i, b := range list {
		out[i] = b.Config
	}
	return out
}

// settings is what the database keeps as JSON: everything but the name,
// which is the row's key, and the secret, which is sealed beside it.
func settingsJSON(c config.Backend) (string, error) {
	c.Name, c.SecretAccessKey = "", ""
	raw, err := json.Marshal(c)
	return string(raw), err
}

func (f *Fleet) boxLocked(create bool) (*secretbox.Box, error) {
	if f.box != nil {
		return f.box, nil
	}
	if !create && f.o.KeyEnv == "" {
		// Opening existing secrets must not invent a new key: that would
		// only fail later, and leave a useless file behind.
		if _, err := statFile(f.o.KeyFile); err != nil {
			return nil, fmt.Errorf("fleet: backends in the database need the key in %s (or %s): %w", f.o.KeyFile, secretbox.EnvKey, err)
		}
	}
	box, created, err := secretbox.Load(f.o.KeyEnv, f.o.KeyFile)
	if err != nil {
		return nil, err
	}
	if created {
		f.o.Logger.Warn("fleet: created a new key for backend secrets; back it up with the database", "key_file", f.o.KeyFile)
	}
	f.box = box
	return box, nil
}

// reloadLocked rebuilds the whole set from the file and the database.
func (f *Fleet) reloadLocked(ctx context.Context) error {
	recs, err := f.o.Store.ListBackendRecords(ctx)
	if err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	var cfgs []config.Backend
	sources := map[string]Source{}
	for _, c := range f.o.File {
		cfgs = append(cfgs, c)
		sources[c.Name] = FromFile
	}
	for _, r := range recs {
		if sources[r.Name] == FromFile {
			f.o.Logger.Warn("fleet: krems3.yaml defines a backend the console also has; the file's settings win", "backend", r.Name)
			continue
		}
		c, err := f.decode(r)
		if err != nil {
			return err
		}
		cfgs = append(cfgs, c)
		sources[c.Name] = FromConsole
	}
	drains, err := f.o.Store.Drains(ctx)
	if err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	next := &state{byName: map[string]*Backend{}}
	var names []string
	for _, c := range cfgs {
		cl, err := backend.New(c, f.o.HTTPClient)
		if err != nil {
			return err
		}
		_, draining := drains[c.Name]
		b := &Backend{Config: c, Client: cl, Source: sources[c.Name], Draining: draining}
		next.list = append(next.list, b)
		next.byName[c.Name] = b
		names = append(names, c.Name)
	}
	if err := f.o.Store.EnsureBackends(ctx, names); err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	f.o.Budget.Configure(cfgs)
	if err := f.o.Budget.Load(ctx); err != nil {
		return fmt.Errorf("fleet: budget: %w", err)
	}
	f.cur.Store(next)
	return nil
}

// StartDrain stops new objects from going to a backend and marks it to be
// emptied; tier.Drainer does the moving.
func (f *Fleet) StartDrain(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Get(name) == nil {
		return store.ErrNotFound
	}
	other := false
	for _, b := range f.List() {
		other = other || (b.Config.Name != name && !b.Draining)
	}
	if !other {
		return ErrNowhereToGo
	}
	if err := f.o.Store.StartDrain(ctx, name); err != nil {
		return err
	}
	return f.refreshDrainsLocked(ctx)
}

// CancelDrain lets a backend take new objects again.
func (f *Fleet) CancelDrain(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Get(name) == nil {
		return store.ErrNotFound
	}
	if err := f.o.Store.CancelDrain(ctx, name); err != nil {
		return err
	}
	return f.refreshDrainsLocked(ctx)
}

// RefreshDrains picks up drains another process started or cancelled
// (`krems3 drain`).
func (f *Fleet) RefreshDrains(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshDrainsLocked(ctx)
}

func (f *Fleet) refreshDrainsLocked(ctx context.Context) error {
	drains, err := f.o.Store.Drains(ctx)
	if err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	next := &state{byName: map[string]*Backend{}}
	changed := false
	for _, b := range f.cur.Load().list {
		c := *b
		_, c.Draining = drains[c.Config.Name]
		changed = changed || c.Draining != b.Draining
		next.list = append(next.list, &c)
		next.byName[c.Config.Name] = &c
	}
	if changed {
		f.cur.Store(next)
	}
	return nil
}

func (f *Fleet) decode(r *store.BackendRecord) (config.Backend, error) {
	var c config.Backend
	if err := json.Unmarshal([]byte(r.Settings), &c); err != nil {
		return c, fmt.Errorf("fleet: backend %s: settings: %w", r.Name, err)
	}
	box, err := f.boxLocked(false)
	if err != nil {
		return c, err
	}
	secret, err := box.Open(r.Secret)
	if err != nil {
		return c, fmt.Errorf("fleet: backend %s: %w (is %s the key it was saved with?)", r.Name, err, f.o.KeyFile)
	}
	c.Name, c.SecretAccessKey = r.Name, secret
	c.Defaults()
	return c, nil
}

// Check probes c's bucket with a listing under a prefix nothing uses: it
// succeeds for a reachable bucket the credentials may read, and fails on a
// wrong endpoint, a missing bucket or refused credentials. It costs the
// backend one list request.
func (f *Fleet) Check(ctx context.Context, c config.Backend) error {
	cl, err := backend.New(c, f.o.HTTPClient)
	if err != nil {
		return &CheckError{err}
	}
	if _, _, err := cl.List(ctx, ".krems3-check/", ""); err != nil {
		return &CheckError{err}
	}
	return nil
}

// Create adds a backend from the console. With check set, the bucket is
// probed first.
func (f *Fleet) Create(ctx context.Context, c config.Backend, check bool) error {
	c.Defaults()
	if err := validate(c); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Get(c.Name) != nil {
		return ErrExists
	}
	if check {
		if err := f.Check(ctx, c); err != nil {
			return err
		}
	}
	box, err := f.boxLocked(true)
	if err != nil {
		return err
	}
	sealed, err := box.Seal(c.SecretAccessKey)
	if err != nil {
		return err
	}
	settings, err := settingsJSON(c)
	if err != nil {
		return err
	}
	if err := f.o.Store.CreateBackendRecord(ctx, &store.BackendRecord{Name: c.Name, Settings: settings, Secret: sealed}); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return ErrExists
		}
		return err
	}
	return f.reloadLocked(ctx)
}

// Update replaces a console backend's settings. An empty secret keeps the
// one it has. With check set, the bucket is probed with the new settings.
func (f *Fleet) Update(ctx context.Context, name string, c config.Backend, check bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.Get(name)
	switch {
	case cur == nil:
		return store.ErrNotFound
	case cur.Source == FromFile:
		return ErrFileManaged
	}
	c.Name = name
	newSecret := c.SecretAccessKey != ""
	if !newSecret {
		c.SecretAccessKey = cur.Config.SecretAccessKey
	}
	c.Defaults()
	if err := validate(c); err != nil {
		return err
	}
	if check {
		if err := f.Check(ctx, c); err != nil {
			return err
		}
	}
	settings, err := settingsJSON(c)
	if err != nil {
		return err
	}
	sealed := ""
	if newSecret {
		box, err := f.boxLocked(true)
		if err != nil {
			return err
		}
		if sealed, err = box.Seal(c.SecretAccessKey); err != nil {
			return err
		}
	}
	if err := f.o.Store.UpdateBackendRecord(ctx, name, settings, sealed); err != nil {
		return err
	}
	return f.reloadLocked(ctx)
}

// Delete removes a console backend that holds nothing any more:
// store.ErrInUse while objects, uploads or jobs still point at it.
func (f *Fleet) Delete(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.Get(name)
	switch {
	case cur == nil:
		return store.ErrNotFound
	case cur.Source == FromFile:
		return ErrFileManaged
	}
	// usage still counted in memory would land on a backend that is gone
	if err := f.o.Budget.Flush(ctx); err != nil {
		return err
	}
	if err := f.o.Store.DeleteBackendRecord(ctx, name); err != nil {
		return err
	}
	return f.reloadLocked(ctx)
}
