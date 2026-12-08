package rest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rustyeddy/trader/service"
)

// ManifestPath is the endpoint of the corpus manifest.
const ManifestPath = "/v1/marketdata/manifest"

// DefaultManifestTimeout bounds one manifest request when Config names none. The
// manifest audits every dataset, which takes tens of seconds on a full data root,
// so it has its own budget, apart from the bars' Timeout.
const DefaultManifestTimeout = 5 * time.Minute

// ManifestFunc is what the manifest handler needs from the application service:
// service.BuildManifest at the current time, or a fake in a test.
type ManifestFunc func(ctx context.Context) (service.Manifest, error)

// manifest serves the corpus manifest as service.Manifest marshals it: the same
// JSON trader data manifest --format json prints. It takes no parameter.
func (h *handler) manifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET", nil)
		return
	}
	for k := range r.URL.Query() {
		writeError(w, http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("unknown parameter %q: the manifest takes none", k), nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.ManifestTimeout)
	defer cancel()
	m, err := h.cfg.Manifest(ctx)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, m)
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "timeout", "the request took too long", nil)
	case errors.Is(err, context.Canceled):
		writeError(w, 499, "cancelled", "the request was cancelled", nil)
	default:
		h.cfg.Log.Error("manifest request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "the request could not be completed", nil)
	}
}
