package httpstate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// ActionSchema names the operator action format, which abacus owns.
const ActionSchema = "abacus.action.v1"

// AnyStore as an action's store means the one that holds the task.
const AnyStore = "*"

// The operator actions.
const (
	ActionAdd   = "add"
	ActionRetry = "retry"
	ActionStop  = "stop"
)

// Outcomes of a failed action: whether the tracker write may have happened.
const (
	OutcomeNotApplied = "not_applied"
	OutcomeUnknown    = "unknown"
)

// Error codes of the actions route and of `lambe act`.
const (
	CodeBadRequest          = "bad_request"
	CodeNotFound            = "not_found"
	CodeUnknownWorkflow     = "unknown_workflow"
	CodeNotEligible         = "not_eligible"
	CodeNotRetryable        = "not_retryable"
	CodeNotStoppable        = "not_stoppable"
	CodeNotOwner            = "not_owner"
	CodeStateChanged        = "state_changed"
	CodeIdempotencyConflict = "idempotency_conflict"
	CodeUnsupported         = "unsupported"
	CodeDaemonUnavailable   = "daemon_unavailable"
	CodeTrackerUnavailable  = "tracker_unavailable"
	CodeUnknownOutcome      = "unknown_outcome"
	// The CLI adds these for another host.
	CodeHostOffline  = "host_offline"
	CodeHostTimeout  = "host_timeout"
	CodeLambeMissing = "lambe_missing"
	CodeIncompatible = "incompatible"
)

// Bounds on the free text of an action.
const (
	maxActionReason = 512
	maxActionLabel  = 128
)

// ActionRequest is the body of POST /api/v1/actions. An absent DryRun
// previews. Store names a store of a multiplexed daemon, or is AnyStore; empty
// means the store the bearer token belongs to.
type ActionRequest struct {
	Schema      string `json:"schema"`
	Action      string `json:"action"`
	Issue       string `json:"issue"`
	Store       string `json:"store,omitempty"`
	Workflow    string `json:"workflow"`
	Reason      string `json:"reason"`
	DryRun      *bool  `json:"dry_run,omitempty"`
	ExpectState string `json:"expect_state"`
	Via         string `json:"via"`
}

// Apply reports whether the request asks for the write.
func (r ActionRequest) Apply() bool { return r.DryRun != nil && !*r.DryRun }

// Validate reports whether the request and its idempotency key are well
// formed. The daemon and the CLI share it.
func (r ActionRequest) Validate(key string) error {
	switch {
	case r.Schema != ActionSchema:
		return errors.New("schema must be " + ActionSchema)
	case r.Action != ActionAdd && r.Action != ActionRetry && r.Action != ActionStop:
		return errors.New("action must be add, retry or stop")
	case !validEnqueueField(r.Issue, false) || strings.HasPrefix(r.Issue, "-"):
		return errors.New("provide a valid issue ID")
	case r.Store != "" && !validActionText(r.Store, maxActionLabel):
		return errors.New("store is not a task store name")
	case r.Action == ActionAdd && !validEnqueueField(r.Workflow, true):
		return errors.New("add requires a configured workflow name")
	case r.Action != ActionAdd && r.Workflow != "":
		return errors.New("only add takes a workflow")
	case r.Action != ActionStop && r.Reason != "":
		return errors.New("only stop takes a reason")
	case r.Reason != "" && !validActionText(r.Reason, maxActionReason):
		return errors.New("reason must be at most 512 bytes of printable text")
	case r.Via != "" && !validActionText(r.Via, maxActionLabel):
		return errors.New("via must be at most 128 bytes of printable text")
	case r.ExpectState != "" && !validActionText(r.ExpectState, maxActionLabel):
		return errors.New("expect_state is not a tracker state")
	case r.Apply() && (!validEnqueueField(key, false) || strings.HasPrefix(key, "-")):
		return errors.New("applying requires a single Idempotency-Key")
	}
	return nil
}

func validActionText(value string, limit int) bool {
	return len(value) <= limit && value == strings.TrimSpace(value) && !strings.ContainsFunc(value, isControl)
}

// ActionResponse is a preview or an applied action. Store is set by a
// multiplexed daemon.
type ActionResponse struct {
	Schema      string   `json:"schema"`
	Action      string   `json:"action"`
	Issue       string   `json:"issue"`
	Store       string   `json:"store,omitempty"`
	Instance    string   `json:"instance"`
	Machine     string   `json:"machine"`
	DryRun      bool     `json:"dry_run"`
	Applied     bool     `json:"applied"`
	Replayed    bool     `json:"replayed"`
	StateBefore string   `json:"state_before"`
	StateAfter  string   `json:"state_after"`
	Effects     []string `json:"effects"`
	ReceiptID   string   `json:"receipt_id,omitempty"`
	At          string   `json:"at"`
}

// ActionError is a refused or failed action. It is also the error an action
// source returns.
type ActionError struct {
	Schema  string `json:"schema"`
	Code    string `json:"error"`
	Message string `json:"message"`
	Outcome string `json:"outcome"`
	// Workflows lists the configured names with unknown_workflow.
	Workflows []string `json:"workflows,omitempty"`
}

// Error implements error.
func (e *ActionError) Error() string { return e.Code + ": " + e.Message }

// NewActionError returns a refusal that wrote nothing.
func NewActionError(code, message string) *ActionError {
	return &ActionError{Schema: ActionSchema, Code: code, Message: message, Outcome: OutcomeNotApplied}
}

// Status is the HTTP status of the error code.
func (e *ActionError) Status() int {
	switch e.Code {
	case CodeBadRequest:
		return http.StatusBadRequest
	case CodeNotFound:
		return http.StatusNotFound
	case CodeStateChanged, CodeIdempotencyConflict:
		return http.StatusConflict
	case CodeDaemonUnavailable, CodeTrackerUnavailable, CodeUnknownOutcome:
		return http.StatusServiceUnavailable
	default:
		return http.StatusUnprocessableEntity
	}
}

type actionSource interface {
	Act(ctx context.Context, req ActionRequest, key string) (ActionResponse, error)
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	fail := func(err *ActionError) { writeJSON(w, err.Status(), err) }
	src, ok := s.source.(actionSource)
	if !ok {
		fail(NewActionError(CodeUnsupported, "this daemon does not take actions"))
		return
	}
	var req ActionRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		fail(NewActionError(CodeBadRequest, "provide one "+ActionSchema+" request"))
		return
	}
	// The body has arrived; its deadline must not cancel the tracker work.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	key := r.Header.Get("Idempotency-Key")
	if len(r.Header.Values("Idempotency-Key")) > 1 {
		fail(NewActionError(CodeBadRequest, "applying requires a single Idempotency-Key"))
		return
	}
	if err := req.Validate(key); err != nil {
		fail(NewActionError(CodeBadRequest, err.Error()))
		return
	}
	resp, err := src.Act(r.Context(), req, key)
	if err != nil {
		var refused *ActionError
		if !errors.As(err, &refused) {
			refused = NewActionError(CodeDaemonUnavailable, "the daemon cannot act now")
		}
		fail(refused)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
