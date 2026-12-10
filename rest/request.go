package rest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/trader/service"
)

// RequestsPath takes a client's whole desired set of datasets (POST, ADR-102);
// RequestsPath/<job id> reports the request's job (GET).
const RequestsPath = "/v1/marketdata/requests"

// requestBodyLimit bounds a request's body: room for an index's constituents.
const requestBodyLimit = 1 << 20

// RequestFunc is what the requests endpoint needs from the application
// service: service.Request with the provider configuration bound, or a fake in
// a test.
type RequestFunc func(ctx context.Context, client string, datasets []service.DatasetRequest, dryRun bool,
	answered func(service.RequestAnswers), report func(service.SeriesRefresh)) (service.RequestReport, error)

type requestBody struct {
	Client   string                   `json:"client"`
	Datasets []service.DatasetRequest `json:"datasets"`
}

// request takes a desired set (POST RequestsPath) or reports a request's job
// (GET RequestsPath/<id>).
//
// With ?dry_run=true it answers 200 with the answers and changes nothing.
// Otherwise it starts a job and answers 202 with its id and the answers once
// they are known; the job then acquires the will_acquire datasets. A refresh or
// request already running, here or in another process, is 409 and changes
// nothing; a malformed set is 400.
func (h *handler) request(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, RequestsPath+"/"); ok {
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		h.jobs.mu.Lock()
		defer h.jobs.mu.Unlock()
		j, found := h.jobs.byID[id]
		if !found || j.Kind != kindRequest {
			writeError(w, http.StatusNotFound, "not_found", "no request job "+id, nil)
			return
		}
		writeJSON(w, http.StatusOK, j)
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body requestBody
	if !decodeBodyUpTo(w, r, &body, requestBodyLimit) {
		return
	}
	if r.URL.Query().Get("dry_run") == "true" {
		rep, err := h.cfg.Request(r.Context(), body.Client, body.Datasets, true, nil, nil)
		if err != nil {
			h.dataError(w, "request", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"answers": rep.Answers})
		return
	}

	h.jobs.mu.Lock()
	if id := h.jobs.running; id != "" {
		h.jobs.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  errorJSON{Code: "refresh_running", Message: "a refresh or request is already running: try again when it ends"},
			"job_id": id,
		})
		return
	}
	j := &refreshJob{ID: newJobID(kindRequest), Kind: kindRequest, State: JobRunning, Started: time.Now().UTC(), Results: []service.SeriesRefresh{}}
	h.jobs.add(j)
	h.jobs.mu.Unlock()

	answered := make(chan struct{})
	var once sync.Once
	go func() {
		rep, err := h.cfg.Request(h.cfg.Background, body.Client, body.Datasets, false, func(a service.RequestAnswers) {
			h.jobs.mu.Lock()
			j.Answers = &a
			h.jobs.mu.Unlock()
			once.Do(func() { close(answered) })
		}, func(s service.SeriesRefresh) {
			h.jobs.mu.Lock()
			j.Results = append(j.Results, s)
			h.jobs.mu.Unlock()
		})
		h.jobs.mu.Lock()
		j.State, j.Ended, j.Plan, j.Datasets = JobDone, time.Now().UTC(), rep.Acquired.Plan, rep.Results
		if len(rep.Acquired.Results) > 0 {
			j.Results = rep.Acquired.Results
		}
		if err != nil {
			j.State, j.Error, j.err = JobFailed, err.Error(), err
			h.cfg.Log.Warn("request job failed", "job_id", j.ID, "error", err)
		}
		h.jobs.running = ""
		h.jobs.mu.Unlock()
		once.Do(func() { close(answered) })
	}()

	select {
	case <-answered:
	case <-r.Context().Done():
		return // the job goes on; the client can read it by id
	}
	h.jobs.mu.Lock()
	defer h.jobs.mu.Unlock()
	if j.Answers == nil {
		// It failed before it answered: nothing changed.
		switch err := j.err; {
		case errors.Is(err, service.ErrRefreshRunning):
			writeJSON(w, http.StatusConflict, map[string]any{"error": errorJSON{Code: "refresh_running", Message: j.Error}, "job_id": j.ID})
		case errors.Is(err, service.ErrInvalidEnrollment), errors.Is(err, service.ErrInvalidDatasetRequest):
			writeError(w, http.StatusBadRequest, "invalid_request", j.Error, nil)
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": errorJSON{Code: "internal", Message: j.Error}, "job_id": j.ID})
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": j.ID, "state": j.State, "answers": j.Answers})
}
