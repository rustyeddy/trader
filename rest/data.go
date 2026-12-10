package rest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/trader/service"
)

// The enrolled-series and refresh endpoints (#805).
const (
	// EnrollmentsPath enrolls a series (POST).
	EnrollmentsPath = "/v1/marketdata/enrollments"
	// WithdrawPath withdraws a series (POST): it stops its refresh and deletes nothing.
	WithdrawPath = "/v1/marketdata/enrollments/withdraw"
	// RefreshPath starts a refresh (POST); RefreshPath/<job id> reports it (GET).
	RefreshPath = "/v1/marketdata/refresh"
)

// keptJobs is how many finished refresh jobs the server remembers.
const keptJobs = 20

// EnrollFunc, WithdrawFunc and RefreshFunc are what the data endpoints need from
// the application service: service.Enroll, service.Withdraw and service.Refresh
// (with the provider configuration bound), or fakes in a test.
type (
	EnrollFunc   func(ctx context.Context, e service.Enrollment) (service.Enrollment, bool, error)
	WithdrawFunc func(ctx context.Context, key service.SeriesKey) (service.Enrollment, error)
	RefreshFunc  func(ctx context.Context, plan func(service.RefreshPlan), report func(service.SeriesRefresh)) (service.RefreshReport, error)
)

type enrollmentJSON struct {
	Enrollment service.Enrollment `json:"enrollment"`
	Changed    bool               `json:"changed"`
}

// JobState is where a refresh job is.
type JobState string

// The job states.
const (
	JobRunning JobState = "running"
	JobDone    JobState = "done"
	// JobFailed: the refresh ended with an error; Results say which series.
	JobFailed JobState = "failed"
)

// refreshJob is one refresh the server started, or one dataset request
// (Kind "request"), whose acquisition is a refresh of its will_acquire series.
// Its fields are guarded by the jobs' mutex.
type refreshJob struct {
	ID      string                  `json:"job_id"`
	Kind    string                  `json:"kind"`
	State   JobState                `json:"state"`
	Started time.Time               `json:"started"`
	Ended   time.Time               `json:"ended,omitzero"`
	Plan    service.RefreshPlan     `json:"plan"`
	Results []service.SeriesRefresh `json:"results"`
	Error   string                  `json:"error,omitempty"`
	// Answers and Datasets are a request's: its immediate answers, and once it
	// ends each acquired dataset's manifest row (its terminal result).
	Answers  *service.RequestAnswers   `json:"answers,omitempty"`
	Datasets []service.ManifestDataset `json:"datasets,omitempty"`
	err      error
}

// The job kinds.
const (
	kindRefresh = "refresh"
	kindRequest = "request"
)

// jobs are the refresh jobs this server started: at most one running, and the
// last keptJobs finished ones.
type jobs struct {
	mu      sync.Mutex
	byID    map[string]*refreshJob
	order   []string
	running string
}

func (h *handler) enroll(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		service.SeriesKey
		From string `json:"from"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	e, changed, err := h.cfg.Enroll(r.Context(), service.Enrollment{SeriesKey: body.SeriesKey, From: body.From})
	if err != nil {
		h.dataError(w, "enroll", err)
		return
	}
	status := http.StatusOK
	if changed {
		status = http.StatusCreated
	}
	writeJSON(w, status, enrollmentJSON{Enrollment: e, Changed: changed})
}

func (h *handler) withdraw(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var key service.SeriesKey
	if !decodeBody(w, r, &key) {
		return
	}
	e, err := h.cfg.Withdraw(r.Context(), key)
	if err != nil {
		h.dataError(w, "withdraw", err)
		return
	}
	writeJSON(w, http.StatusOK, enrollmentJSON{Enrollment: e, Changed: true})
}

// refresh starts a refresh job (POST RefreshPath) and answers 202 with its id
// and download plan, once the plan is known; or reports a job (GET
// RefreshPath/<id>). A refresh already running, here or in another process,
// is 409.
func (h *handler) refresh(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, RefreshPath+"/"); ok {
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		h.jobs.mu.Lock()
		defer h.jobs.mu.Unlock()
		j, found := h.jobs.byID[id]
		if !found || j.Kind != kindRefresh {
			writeError(w, http.StatusNotFound, "not_found", "no refresh job "+id, nil)
			return
		}
		writeJSON(w, http.StatusOK, j)
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	h.jobs.mu.Lock()
	if id := h.jobs.running; id != "" {
		h.jobs.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  errorJSON{Code: "refresh_running", Message: "a refresh is already running"},
			"job_id": id,
		})
		return
	}
	j := &refreshJob{ID: newJobID(kindRefresh), Kind: kindRefresh, State: JobRunning, Started: time.Now().UTC(), Results: []service.SeriesRefresh{}}
	h.jobs.add(j)
	h.jobs.mu.Unlock()

	planned := make(chan struct{})
	var once sync.Once
	go func() {
		report, err := h.cfg.Refresh(h.cfg.Background, func(p service.RefreshPlan) {
			h.jobs.mu.Lock()
			j.Plan = p
			h.jobs.mu.Unlock()
			once.Do(func() { close(planned) })
		}, func(s service.SeriesRefresh) {
			h.jobs.mu.Lock()
			j.Results = append(j.Results, s)
			h.jobs.mu.Unlock()
		})
		h.jobs.mu.Lock()
		j.State, j.Ended = JobDone, time.Now().UTC()
		if err != nil {
			j.State, j.Error, j.err = JobFailed, err.Error(), err
			h.cfg.Log.Warn("refresh job failed", "job_id", j.ID, "error", err)
		}
		if len(report.Plan.Items) > 0 || j.Plan.Items == nil {
			j.Plan = report.Plan
		}
		h.jobs.running = ""
		h.jobs.mu.Unlock()
		once.Do(func() { close(planned) })
	}()

	select {
	case <-planned:
	case <-r.Context().Done():
		return // the job goes on; the client can read it by id
	}
	h.jobs.mu.Lock()
	defer h.jobs.mu.Unlock()
	if j.State == JobFailed && j.Plan.Items == nil {
		// It failed before it planned: nothing ran.
		status, code := http.StatusInternalServerError, "internal"
		if errors.Is(j.err, service.ErrRefreshRunning) {
			status, code = http.StatusConflict, "refresh_running"
		}
		writeJSON(w, status, map[string]any{"error": errorJSON{Code: code, Message: j.Error}, "job_id": j.ID})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": j.ID, "state": j.State, "plan": j.Plan})
}

// add records a new running job and forgets the oldest finished ones. The
// caller holds the mutex.
func (js *jobs) add(j *refreshJob) {
	if js.byID == nil {
		js.byID = map[string]*refreshJob{}
	}
	js.byID[j.ID] = j
	js.order = append(js.order, j.ID)
	js.running = j.ID
	for len(js.order) > keptJobs+1 {
		delete(js.byID, js.order[0])
		js.order = js.order[1:]
	}
}

func newJobID(kind string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%s_%s", kind, time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:]))
}

// dataError maps an application-service error of the data endpoints to a status.
func (h *handler) dataError(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, service.ErrUnsupportedSeries):
		writeError(w, http.StatusUnprocessableEntity, "unsupported", err.Error(), nil)
	case errors.Is(err, service.ErrNotEnrolled):
		writeError(w, http.StatusNotFound, "not_enrolled", err.Error(), nil)
	case errors.Is(err, service.ErrInvalidEnrollment), errors.Is(err, service.ErrInvalidDatasetRequest):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
	default:
		h.cfg.Log.Error(what+" failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "the request could not be completed", nil)
	}
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use "+method, nil)
	return false
}

// decodeBody reads a small JSON body strictly: unknown fields are an error.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeBodyUpTo(w, r, v, 1<<16)
}

// decodeBodyUpTo is decodeBody for a body of at most limit bytes.
func decodeBodyUpTo(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "body: "+err.Error(), nil)
		return false
	}
	return true
}
