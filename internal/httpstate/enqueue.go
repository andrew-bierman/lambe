package httpstate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// ErrEnqueueInvalid reports an issue or workflow that cannot be enqueued.
var ErrEnqueueInvalid = errors.New("issue or workflow is not eligible for enqueue")

// ErrEnqueueConflict reports conflicting reuse of an idempotency key.
var ErrEnqueueConflict = errors.New("enqueue key conflicts with its recorded request")

// ErrEnqueueUnavailable reports a daemon with no operational tracker.
var ErrEnqueueUnavailable = errors.New("enqueue is unavailable")

// EnqueueRequest selects an existing issue and configured workflow.
type EnqueueRequest struct {
	Issue    string `json:"issue"`
	Workflow string `json:"workflow"`
	DryRun   *bool  `json:"dry_run,omitempty"`
}

// EnqueueResponse is the preview or receipt for POST /api/v1/enqueue.
type EnqueueResponse struct {
	SchemaVersion int    `json:"schema_version"`
	Issue         string `json:"issue"`
	Workflow      string `json:"workflow"`
	ReceiptID     string `json:"receipt_id,omitempty"`
	Applied       bool   `json:"applied"`
	WouldAddLabel bool   `json:"would_add_label"`
}

type enqueueSource interface {
	Enqueue(ctx context.Context, req EnqueueRequest, key string) (EnqueueResponse, error)
}

func (s *Server) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(enqueueSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "enqueue_unavailable", ErrEnqueueUnavailable.Error())
		return
	}
	var req EnqueueRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		!validEnqueueField(req.Issue, false) || strings.HasPrefix(req.Issue, "-") || !validEnqueueField(req.Workflow, true) {
		writeAuthError(w, http.StatusBadRequest, "bad_request", "provide an issue, configured workflow and optional dry_run boolean")
		return
	}
	// The body has arrived; its deadline must not cancel the tracker work.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	key := r.Header.Get("Idempotency-Key")
	if req.DryRun != nil && !*req.DryRun && (!validEnqueueField(key, false) || len(r.Header.Values("Idempotency-Key")) != 1) {
		writeAuthError(w, http.StatusBadRequest, "bad_request", "applying requires a single Idempotency-Key")
		return
	}
	resp, err := src.Enqueue(r.Context(), req, key)
	switch {
	case errors.Is(err, ErrEnqueueInvalid):
		writeAuthError(w, http.StatusUnprocessableEntity, "enqueue_invalid", ErrEnqueueInvalid.Error())
	case errors.Is(err, ErrEnqueueConflict):
		writeAuthError(w, http.StatusConflict, "enqueue_conflict", ErrEnqueueConflict.Error())
	case err != nil:
		writeAuthError(w, http.StatusServiceUnavailable, "enqueue_unavailable", ErrEnqueueUnavailable.Error())
	default:
		resp.SchemaVersion = SchemaVersion
		writeJSON(w, http.StatusOK, resp)
	}
}

func validEnqueueField(value string, allowSpace bool) bool {
	return value != "" && value == strings.TrimSpace(value) && len(value) <= 128 && strings.IndexFunc(value, func(r rune) bool {
		return isControl(r) || (!allowSpace && unicode.IsSpace(r))
	}) == -1
}

func isControl(r rune) bool { return unicode.IsControl(r) }
