package console

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/youngjun-99/krems3/internal/store"
)

type uploadView struct {
	UploadID  string `json:"upload_id"`
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	Backend   string `json:"backend"`
	CreatedAt int64  `json:"created_at"`
	Parts     int    `json:"parts"`
	Bytes     int64  `json:"bytes"`
	HintBytes int64  `json:"hint_bytes"`
}

func (c *Console) listUploads(w http.ResponseWriter, r *http.Request, _ *principal) error {
	bucket := r.URL.Query().Get("bucket")
	if bucket != "" {
		if _, err := c.bucket(bucket); err != nil {
			return err
		}
	}
	list, err := c.st.ActiveUploads(r.Context(), bucket, 1000)
	if err != nil {
		return err
	}
	out := make([]uploadView, 0, len(list))
	for _, u := range list {
		out = append(out, uploadView{
			UploadID: u.ID, Bucket: u.Bucket, Key: u.Key, Backend: u.Backend, CreatedAt: u.CreatedAt,
			Parts: u.Parts, Bytes: u.Bytes,
			HintBytes: u.HintBytes,
		})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// abortUpload aborts through the gateway's AbortMultipartUpload.
func (c *Console) abortUpload(w http.ResponseWriter, r *http.Request, _ *principal) error {
	id := r.PathValue("upload_id")
	u, err := c.st.UploadByID(r.Context(), id)
	if errors.Is(err, store.ErrNoSuchUpload) || (err == nil && u.State != store.UploadActive) {
		return notFound("no such upload")
	}
	if err != nil {
		return err
	}
	if _, err := c.call(s3Request(r.Context(), http.MethodDelete, u.Bucket, u.Key, url.Values{"uploadId": {u.ID}}, nil, nil, 0)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type jobView struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Backend   string `json:"backend"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Attempts  int    `json:"attempts"`
	NextAt    int64  `json:"next_at"`
	LastError string `json:"last_error"`
	CreatedAt int64  `json:"created_at"`
	DiedAt    int64  `json:"died_at"`
}

func (c *Console) listJobs(w http.ResponseWriter, r *http.Request, _ *principal) error {
	q := r.URL.Query()
	var dead bool
	switch q.Get("state") {
	case "", "queued":
	case "dead":
		dead = true
	default:
		return invalid("state must be queued or dead")
	}
	limit, err := intParam(q, "limit", 100, 500)
	if err != nil {
		return err
	}
	if limit == 0 {
		limit = 100
	}
	offset, err := intParam(q, "offset", 0, 1<<31-1)
	if err != nil {
		return err
	}
	list, total, err := c.st.ListJobs(r.Context(), dead, limit, offset)
	if err != nil {
		return err
	}
	items := make([]jobView, 0, len(list))
	for _, j := range list {
		items = append(items, jobView{ID: j.ID, Kind: j.Kind, Backend: j.Backend, Path: j.Path, Bytes: j.Bytes,
			Attempts: j.Attempts, NextAt: j.NextAt, LastError: j.LastError, CreatedAt: j.CreatedAt, DiedAt: j.DiedAt})
	}
	writeJSON(w, http.StatusOK, struct {
		Items []jobView `json:"items"`
		Total int64     `json:"total"`
	}{items, total})
	return nil
}

func jobID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, notFound("no such dead job")
	}
	return id, nil
}

func (c *Console) retryJob(w http.ResponseWriter, r *http.Request, _ *principal) error {
	id, err := jobID(r)
	if err != nil {
		return err
	}
	if err := c.st.RetryDeadJob(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		return notFound("no such dead job")
	} else if err != nil {
		return err
	}
	c.wakeJobs()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (c *Console) discardJob(w http.ResponseWriter, r *http.Request, _ *principal) error {
	id, err := jobID(r)
	if err != nil {
		return err
	}
	if err := c.st.DiscardDeadJob(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		return notFound("no such dead job")
	} else if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
