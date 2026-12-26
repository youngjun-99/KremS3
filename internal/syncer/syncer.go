// Package syncer compares what each backend bucket holds with krems3's
// database, and with Apply set repairs the difference: copies nothing points
// at are queued for deletion, objects the database lost are imported back,
// and used_bytes is recomputed.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/youngjun-99/krems3/internal/backend"
	"github.com/youngjun-99/krems3/internal/budget"
	"github.com/youngjun-99/krems3/internal/gateway"
	"github.com/youngjun-99/krems3/internal/pathfmt"
	"github.com/youngjun-99/krems3/internal/store"
)

type Syncer struct {
	Store    *store.Store
	Budget   *budget.Budget
	Backends []*gateway.Backend
	Apply    bool
	// Progress, if set, is told about each listing page.
	Progress func(backend string, scanned int)
}

// Entry is one copy on a backend.
type Entry struct {
	Backend string
	Path    string
	Bucket  string
	Key     string
	Size    int64
}

type Report struct {
	Backend   string
	Scanned   int
	OK        int
	Pending   int      // uploads or deletions in flight
	Foreign   []string // paths krems3 did not write
	Orphans   []Entry  // krems3 copies nothing points at
	Conflicts []Entry  // unreferenced copies newer than the live one; left alone
	Imported  []Entry  // copies of keys the database had lost
	Missing   []*store.Object
	Applied   bool
}

type copyInfo struct {
	Entry
	parsed pathfmt.Parsed
}

// Run scans the named backend, or every backend when only is empty.
func (s *Syncer) Run(ctx context.Context, only string) ([]*Report, error) {
	var targets []*gateway.Backend
	for _, b := range s.Backends {
		if only == "" || b.Config.Name == only {
			targets = append(targets, b)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("sync: no backend named %q", only)
	}

	reports := map[string]*Report{}
	// Copies of keys the database does not know, across all scanned
	// backends, so the newest one can be imported.
	unknown := map[string][]copyInfo{}
	for _, b := range targets {
		r, unk, err := s.scan(ctx, b)
		if err != nil {
			return nil, err
		}
		reports[b.Config.Name] = r
		for k, v := range unk {
			unknown[k] = append(unknown[k], v...)
		}
	}

	for _, copies := range unknown {
		newest := copies[0]
		for _, c := range copies[1:] {
			if compareUUID(c.parsed.ID[:], newest.parsed.ID[:]) > 0 {
				newest = c
			}
		}
		for _, c := range copies {
			r := reports[c.Backend]
			if c.Path == newest.Path && c.Backend == newest.Backend {
				r.Imported = append(r.Imported, c.Entry)
			} else {
				r.Orphans = append(r.Orphans, c.Entry)
			}
		}
	}

	out := make([]*Report, 0, len(targets))
	for _, b := range targets {
		out = append(out, reports[b.Config.Name])
	}
	if !s.Apply {
		return out, nil
	}
	clients := map[string]*backend.Client{}
	for _, b := range targets {
		clients[b.Config.Name] = b.Client
	}
	for _, r := range out {
		if err := s.apply(ctx, r, clients[r.Backend]); err != nil {
			return out, err
		}
		r.Applied = true
	}
	if _, _, err := s.Store.RecomputeUsed(ctx); err != nil {
		return out, err
	}
	return out, nil
}

func compareUUID(a, b []byte) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func (s *Syncer) scan(ctx context.Context, b *gateway.Backend) (*Report, map[string][]copyInfo, error) {
	name := b.Config.Name
	r := &Report{Backend: name}

	// List first, then read the references: a copy written before the
	// listing finished is referenced by then (an intent becomes an object
	// atomically), so nothing in flight is mistaken for garbage.
	var listed []backend.ListEntry
	token := ""
	for {
		if err := s.Budget.Charge(name, "ListObjectsV2", true); err != nil {
			return nil, nil, fmt.Errorf("sync %s: %w", name, err)
		}
		page, next, err := b.Client.List(ctx, "", token)
		if err != nil {
			return nil, nil, err
		}
		listed = append(listed, page...)
		if s.Progress != nil {
			s.Progress(name, len(listed))
		}
		if next == "" {
			break
		}
		token = next
	}
	refs, err := s.Store.ReferencedPaths(ctx, name)
	if err != nil {
		return nil, nil, err
	}

	seen := map[string]bool{}
	unknown := map[string][]copyInfo{}
	for _, e := range listed {
		r.Scanned++
		seen[e.Key] = true
		p, ok := pathfmt.Parse(e.Key)
		if !ok {
			r.Foreign = append(r.Foreign, e.Key)
			continue
		}
		switch refs[e.Key] {
		case store.RefObject:
			r.OK++
			continue
		case store.RefIntent, store.RefJob, store.RefUpload:
			r.Pending++
			continue
		}
		entry := Entry{Backend: name, Path: e.Key, Bucket: p.Bucket, Key: p.Key, Size: e.Size}
		live, err := s.Store.Get(ctx, p.Bucket, p.Key)
		switch {
		case errors.Is(err, store.ErrNotFound):
			unknown[p.Bucket+"/"+p.Key] = append(unknown[p.Bucket+"/"+p.Key], copyInfo{entry, p})
		case err != nil:
			return nil, nil, err
		case live.Path == e.Key:
			r.OK++ // committed after the references were read
		default:
			// The key lives at another path. A copy newer than the live one
			// suggests the database was restored from an old backup: report
			// it rather than delete what may be the latest data.
			if lp, ok := pathfmt.Parse(live.Path); ok && compareUUID(p.ID[:], lp.ID[:]) > 0 {
				r.Conflicts = append(r.Conflicts, entry)
			} else {
				r.Orphans = append(r.Orphans, entry)
			}
		}
	}

	objs, err := s.Store.ObjectsOn(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	for _, o := range objs {
		if !seen[o.Path] {
			r.Missing = append(r.Missing, o)
		}
	}
	return r, unknown, nil
}

func (s *Syncer) apply(ctx context.Context, r *Report, c *backend.Client) error {
	for _, o := range r.Orphans {
		if err := s.Store.EnqueueOrphan(ctx, o.Backend, o.Path, o.Size); err != nil {
			return err
		}
	}
	var kept []Entry
	for _, e := range r.Imported {
		if err := s.Budget.Charge(e.Backend, "HeadObject", true); err != nil {
			return fmt.Errorf("sync %s: %w", e.Backend, err)
		}
		hdr, size, err := c.Head(ctx, e.Path)
		if backend.IsStatus(err, http.StatusNotFound) {
			continue // deleted since the listing
		}
		if err != nil {
			return err
		}
		p, _ := pathfmt.Parse(e.Path)
		written := time.Unix(p.ID.Time().UnixTime()).UnixMilli()
		obj := &store.Object{
			Bucket: e.Bucket, Key: e.Key, Backend: e.Backend, Path: e.Path, Size: size,
			ETag: strings.Trim(hdr.Get("ETag"), `"`), ContentType: hdr.Get("Content-Type"),
			Meta: metaFromBackend(hdr), CreatedAt: written, UpdatedAt: written,
		}
		if obj.ContentType == "" {
			obj.ContentType = "binary/octet-stream"
		}
		ok, err := s.Store.ImportObject(ctx, obj)
		if err != nil {
			return err
		}
		if ok {
			kept = append(kept, e)
		}
	}
	r.Imported = kept
	return nil
}

// metaFromBackend recovers the metadata krems3 wrote next to the bytes.
func metaFromBackend(h http.Header) map[string]string {
	m := map[string]string{}
	for _, name := range []string{"Cache-Control", "Content-Disposition", "Content-Language"} {
		if v := h.Get(name); v != "" {
			m[name] = v
		}
	}
	for name, vals := range h {
		if l := strings.ToLower(name); strings.HasPrefix(l, "x-amz-meta-") {
			m[l] = strings.Join(vals, ",")
		}
	}
	return m
}
