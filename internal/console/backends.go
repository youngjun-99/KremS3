package console

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/fleet"
	"github.com/youngjun-99/krems3/internal/store"
)

// backendSettings is a backend as the console edits it. The secret is
// write-only: it is never sent back, and an empty one on update keeps the
// stored secret.
type backendSettings struct {
	Name            string           `json:"name"`
	Provider        string           `json:"provider"`
	Source          string           `json:"source,omitempty"`
	Tier            string           `json:"tier"`
	Endpoint        string           `json:"endpoint"`
	Region          string           `json:"region"`
	Bucket          string           `json:"bucket"`
	AccessKeyID     string           `json:"access_key_id"`
	SecretAccessKey string           `json:"secret_access_key,omitempty"`
	QuotaBytes      int64            `json:"quota_bytes"`
	Unmetered       []string         `json:"unmetered"`
	RequestPools    []config.Pool    `json:"request_pools"`
	Period          config.Period    `json:"period"`
	Redirect        redirectSettings `json:"redirect"`
}

type redirectSettings struct {
	Mode       string `json:"mode"`        // "", presign or public
	TTLMinutes int64  `json:"ttl_minutes"` // presign
	URL        string `json:"url"`         // public
}

func toSettings(b *fleet.Backend) backendSettings {
	c := b.Config
	return backendSettings{
		Name: c.Name, Provider: c.Provider, Source: string(b.Source), Tier: string(c.Tier),
		Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, AccessKeyID: c.AccessKeyID,
		QuotaBytes: int64(c.QuotaBytes), Unmetered: c.Unmetered, RequestPools: c.RequestPools, Period: c.Period,
		Redirect: redirectSettings{Mode: c.Redirect.Mode, TTLMinutes: int64(time.Duration(c.Redirect.TTL) / time.Minute), URL: c.Redirect.URL},
	}
}

func (s backendSettings) config() config.Backend {
	return config.Backend{
		Name: s.Name, Provider: s.Provider, Tier: config.Tier(s.Tier),
		Endpoint: s.Endpoint, Region: s.Region, Bucket: s.Bucket,
		AccessKeyID: s.AccessKeyID, SecretAccessKey: s.SecretAccessKey,
		QuotaBytes: config.Size(s.QuotaBytes), Unmetered: s.Unmetered, RequestPools: s.RequestPools, Period: s.Period,
		Redirect: config.Redirect{Mode: s.Redirect.Mode, TTL: config.Duration(time.Duration(s.Redirect.TTLMinutes) * time.Minute), URL: s.Redirect.URL},
	}
}

func (c *Console) listBackends(w http.ResponseWriter, r *http.Request, _ *principal) error {
	list := c.fleet.List()
	out := make([]backendSettings, 0, len(list))
	for _, b := range list {
		out = append(out, toSettings(b))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

type backendRequest struct {
	backendSettings
	// SkipCheck saves without probing the bucket first.
	SkipCheck bool `json:"skip_check"`
}

func (c *Console) createBackend(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req backendRequest
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	if req.SecretAccessKey == "" {
		return invalid("the secret access key is required")
	}
	if err := c.fleet.Create(r.Context(), req.config(), !req.SkipCheck); err != nil {
		return backendError(err)
	}
	c.log.Info("console: backend added", "backend", req.Name, "by", p.user.Username)
	writeJSON(w, http.StatusCreated, toSettings(c.fleet.Get(req.Name)))
	return nil
}

func (c *Console) updateBackend(w http.ResponseWriter, r *http.Request, p *principal) error {
	name := r.PathValue("name")
	var req backendRequest
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	if req.Name != "" && req.Name != name {
		return invalid("a backend cannot be renamed: objects record where they live by its name")
	}
	if err := c.fleet.Update(r.Context(), name, req.config(), !req.SkipCheck); err != nil {
		return backendError(err)
	}
	c.log.Info("console: backend changed", "backend", name, "by", p.user.Username, "new_secret", req.SecretAccessKey != "")
	writeJSON(w, http.StatusOK, toSettings(c.fleet.Get(name)))
	return nil
}

func (c *Console) deleteBackend(w http.ResponseWriter, r *http.Request, p *principal) error {
	name := r.PathValue("name")
	if err := c.fleet.Delete(r.Context(), name); err != nil {
		if errors.Is(err, store.ErrInUse) {
			u, uerr := c.st.BackendUsage(r.Context(), name)
			if uerr != nil {
				return uerr
			}
			return errorf(http.StatusConflict, "backend_in_use", fmt.Sprintf(
				"%s still holds %d objects, %d unfinished uploads, %d reservations and %d jobs; move or delete them first",
				name, u.Objects, u.Uploads, u.Intents, u.Jobs))
		}
		return backendError(err)
	}
	c.log.Info("console: backend removed", "backend", name, "by", p.user.Username)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// startDrain stops new objects from going to a backend and has everything on
// it moved to the others.
func (c *Console) startDrain(w http.ResponseWriter, r *http.Request, p *principal) error {
	name := r.PathValue("name")
	if err := c.fleet.StartDrain(r.Context(), name); err != nil {
		return backendError(err)
	}
	c.wakeDrain()
	c.log.Info("console: backend draining", "backend", name, "by", p.user.Username)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (c *Console) cancelDrain(w http.ResponseWriter, r *http.Request, p *principal) error {
	name := r.PathValue("name")
	if err := c.fleet.CancelDrain(r.Context(), name); err != nil {
		return backendError(err)
	}
	c.log.Info("console: backend drain cancelled", "backend", name, "by", p.user.Username)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func backendError(err error) error {
	var ce *fleet.CheckError
	switch {
	case errors.As(err, &ce):
		return errorf(http.StatusBadRequest, "backend_check_failed", ce.Err.Error())
	case errors.Is(err, fleet.ErrExists):
		return conflict("a backend with this name exists")
	case errors.Is(err, fleet.ErrFileManaged):
		return errorf(http.StatusConflict, "file_managed", "this backend is defined in krems3.yaml; change it there")
	case errors.Is(err, fleet.ErrNowhereToGo):
		return errorf(http.StatusConflict, "nowhere_to_drain", "no other backend takes new objects; add one first")
	case errors.Is(err, store.ErrNotFound):
		return notFound("no such backend")
	case errors.Is(err, store.ErrInUse):
		return errorf(http.StatusConflict, "backend_in_use", "the backend still holds data")
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return err
	}
	var ie *fleet.InvalidError
	if errors.As(err, &ie) {
		return invalid(ie.Error())
	}
	return err
}
