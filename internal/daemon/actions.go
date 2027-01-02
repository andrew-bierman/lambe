package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// actionsLog is the audit file under the state directory.
const actionsLog = "actions.jsonl"

// defaultStopReason is recorded when a stop names none.
const defaultStopReason = "stopped by operator"

// Audit phases.
const (
	auditAttempt = "attempt"
	auditOK      = "ok"
	auditError   = "error"
	auditUnknown = "unknown"
)

type auditLine struct {
	Time           string `json:"time"`
	Action         string `json:"action"`
	Store          string `json:"store,omitempty"` // of a multiplexed daemon
	Issue          string `json:"issue"`
	Workflow       string `json:"workflow,omitempty"`
	Via            string `json:"via,omitempty"`
	Receipt        string `json:"receipt"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	StopReason     string `json:"stop_reason,omitempty"`
	Phase          string `json:"phase"`
	StateBefore    string `json:"state_before,omitempty"`
	StateAfter     string `json:"state_after,omitempty"`
	Error          string `json:"error,omitempty"`
}

// newAuditLine is the attempt line of req.
func newAuditLine(req httpstate.ActionRequest, key string) auditLine {
	line := auditLine{
		Action: req.Action, Store: req.Store, Issue: req.Issue, Workflow: req.Workflow, Via: req.Via,
		IdempotencyKey: key, Phase: auditAttempt,
	}
	if req.Action == httpstate.ActionStop {
		line.StopReason = req.Reason
		if line.StopReason == "" {
			line.StopReason = defaultStopReason
		}
	}
	return line
}

// finish turns the attempt line into the outcome line for err.
func (l *auditLine) finish(err error) {
	l.Phase = auditOK
	if err == nil {
		return
	}
	l.Phase, l.Error = auditError, err.Error()
	var refused *httpstate.ActionError
	if errors.As(err, &refused) && refused.Outcome == httpstate.OutcomeUnknown {
		l.Phase = auditUnknown
	}
}

// actionReceipt is reserved before the tracker write and completed after it.
type actionReceipt struct {
	Action   string                   `json:"action"`
	Issue    string                   `json:"issue"`
	Workflow string                   `json:"workflow,omitempty"`
	Tracker  string                   `json:"tracker"`
	Done     bool                     `json:"done"`
	Response httpstate.ActionResponse `json:"response"`
}

// matches reports whether the receipt is for the same action as req.
func (r actionReceipt) matches(req httpstate.ActionRequest) bool {
	return r.Action == req.Action && r.Issue == req.Issue && r.Workflow == req.Workflow
}

// loopControl is the part of the loop an action steers.
type loopControl interface {
	Running(id string) bool
	Rearm(ctx context.Context, issue tracker.Issue) error
}

// act previews or applies one operator action. It holds the cycle mutex
// throughout, so no tick runs between the eligibility check and the write.
func (d *Daemon) act(ctx context.Context, req httpstate.ActionRequest, key string) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	if !d.config().StateAPI.Actions {
		return empty, actionsOff()
	}
	// A multiplexed store tags its responses and audit lines with its name.
	switch named := req.Store; {
	case named == "" || named == httpstate.AnyStore || d.supervises(named):
		req.Store = d.config().Store
	default:
		return empty, unknownStore(named)
	}
	if !d.awaitCycleLock(ctx) {
		return empty, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, "the daemon is busy; nothing was written")
	}
	defer d.cycleMu.Unlock()
	if d.runCtx.Err() != nil {
		return empty, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, "the daemon is stopping")
	}
	// The checks share one tracker read, which can take tens of seconds on a
	// large GitHub Project. A write still invalidates it.
	ctx, release := tracker.WithReadSnapshotScope(ctx)
	defer release()
	if !req.Apply() {
		resp, err := d.plan(ctx, req)
		return resp, err
	}
	// A client that gives up must not cancel a write half-way.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.cycleBound())
	defer cancel()

	receiptID, path := d.receipt("action", key)
	// A completed receipt is a replay: return the original result without
	// writing a second audit pair or touching the tracker.
	var saved actionReceipt
	if found, err := readReceipt(path, &saved); err != nil {
		return empty, unknownOutcome("read the action receipt", err)
	} else if found && saved.Done && saved.matches(req) {
		saved.Response.Replayed = true
		d.log.Info("operator action applied", "action", req.Action, "issue", req.Issue, "receipt", receiptID, "replayed", true)
		d.scheduleDispatch()
		return saved.Response, nil
	}
	line := newAuditLine(req, key)
	line.Receipt = receiptID
	if err := appendAudit(d.opts.StateDir, line); err != nil {
		d.log.Error("action blocked: audit log is not writable", "error", err)
		return empty, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, "the audit log is not writable; nothing was written")
	}
	resp, err := d.apply(wctx, req, key, receiptID, path)
	line.StateBefore, line.StateAfter = resp.StateBefore, resp.StateAfter
	line.finish(err)
	if auditErr := appendAudit(d.opts.StateDir, line); auditErr != nil {
		d.log.Error("action outcome not audited", "receipt", receiptID, "error", auditErr)
	}
	if err != nil {
		return empty, err
	}
	d.log.Info("operator action applied", "action", req.Action, "issue", req.Issue, "receipt", receiptID, "replayed", resp.Replayed)
	d.scheduleDispatch()
	return resp, nil
}

func (d *Daemon) apply(ctx context.Context, req httpstate.ActionRequest, key, receiptID, path string) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	var saved actionReceipt
	found, err := readReceipt(path, &saved)
	if err != nil {
		return empty, unknownOutcome("read the action receipt", err)
	}
	if found {
		if !saved.matches(req) {
			return empty, httpstate.NewActionError(httpstate.CodeIdempotencyConflict, "this key was used for a different action")
		}
		if len(d.config().Trackers) == 0 || d.config().Trackers[0].Path != saved.Tracker {
			return empty, httpstate.NewActionError(httpstate.CodeIdempotencyConflict, "this key belongs to another task store")
		}
	}

	// An unfinished receipt whose write reached the tracker skips the checks:
	// the issue no longer looks as it did before.
	written := false
	if found && req.Action != httpstate.ActionAdd {
		parker, ok := d.parker()
		if !ok {
			return empty, unsupported()
		}
		if written, err = parker.HasActionReceipt(ctx, req.Issue, receiptID); err != nil {
			return empty, unknownOutcome("read the tracker", err)
		}
	}
	record := saved
	// add reconciles through its enqueue receipt.
	if !written && (!found || req.Action != httpstate.ActionAdd) {
		resp, err := d.plan(ctx, req)
		if err != nil {
			return empty, err
		}
		record = actionReceipt{Action: req.Action, Issue: req.Issue, Workflow: req.Workflow, Tracker: d.config().Trackers[0].Path, Response: resp}
		record.Response.DryRun, record.Response.ReceiptID = false, receiptID
		// Reserve before writing so a lost reply can be reconciled.
		if err := writeReceipt(path, record); err != nil {
			return empty, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, "cannot save the receipt; nothing was written")
		}
	}

	if err := d.write(ctx, req, key, receiptID); err != nil {
		var refused *httpstate.ActionError
		// A refusal proves nothing was written, so the reservation goes and
		// the key is judged afresh next time.
		if errors.As(err, &refused) && refused.Outcome == httpstate.OutcomeNotApplied {
			_ = os.Remove(path)
		}
		return record.Response, err
	}
	record.Done = true
	record.Response.Applied = true
	record.Response.At = time.Now().UTC().Format(time.RFC3339)
	if after, err := d.readIssue(ctx, req.Issue); err == nil && req.Action == httpstate.ActionStop {
		record.Response.StateAfter = after.Status.String() // blocked where needs-human is unconfigured
	}
	if err := writeReceipt(path, record); err != nil {
		return record.Response, unknownOutcome("save the receipt", err)
	}
	return record.Response, nil
}

func (d *Daemon) write(ctx context.Context, req httpstate.ActionRequest, key, receiptID string) error {
	if req.Action == httpstate.ActionAdd {
		dryRun := false
		_, err := d.enqueueLocked(ctx, httpstate.EnqueueRequest{Issue: req.Issue, Workflow: req.Workflow, DryRun: &dryRun}, "act:"+key)
		switch {
		case errors.Is(err, httpstate.ErrEnqueueInvalid):
			return httpstate.NewActionError(httpstate.CodeNotEligible, err.Error())
		case errors.Is(err, httpstate.ErrEnqueueConflict):
			return httpstate.NewActionError(httpstate.CodeIdempotencyConflict, err.Error())
		case errors.Is(err, httpstate.ErrEnqueueUnavailable):
			return unsupported()
		case err != nil:
			return unknownOutcome("add the workflow label", err)
		}
		return nil
	}
	parker, ok := d.parker()
	if !ok {
		return unsupported()
	}
	var err error
	if req.Action == httpstate.ActionStop {
		reason := req.Reason
		if reason == "" {
			reason = defaultStopReason
		}
		err = parker.Park(ctx, req.Issue, reason, receiptID)
	} else {
		err = parker.Unpark(ctx, req.Issue, receiptID)
	}
	switch {
	case errors.Is(err, tracker.ErrNoParkStatus):
		return httpstate.NewActionError(httpstate.CodeUnsupported, err.Error())
	case errors.Is(err, tracker.ErrNotOwner):
		return httpstate.NewActionError(httpstate.CodeNotOwner, err.Error())
	case errors.Is(err, tracker.ErrLostRace):
		return httpstate.NewActionError(httpstate.CodeStateChanged, err.Error())
	case err != nil:
		return unknownOutcome(req.Action+" the issue", err)
	}
	if loop, ok := d.loop.(loopControl); ok && req.Action == httpstate.ActionRetry {
		issue, err := d.readIssue(ctx, req.Issue)
		// A resent retry can find the issue already claimed again.
		if err == nil && issue.Status == tracker.StatusOpen {
			err = loop.Rearm(ctx, issue)
		}
		if err != nil {
			return unknownOutcome("schedule the retried run", err)
		}
	}
	return nil
}

// plan runs the eligibility checks and describes what applying would do. It
// writes nothing.
func (d *Daemon) plan(ctx context.Context, req httpstate.ActionRequest) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	refuse := func(code, message string) (httpstate.ActionResponse, error) {
		return empty, httpstate.NewActionError(code, message)
	}
	if d.opts.SymphonyProfile || d.primary == nil || len(d.config().Trackers) == 0 {
		return empty, unsupported()
	}
	cfg := d.config()
	if req.Action == httpstate.ActionAdd {
		names := make([]string, 0, len(cfg.Workflows))
		for _, w := range cfg.Workflows {
			names = append(names, w.Name)
		}
		if !slices.Contains(names, req.Workflow) {
			err := httpstate.NewActionError(httpstate.CodeUnknownWorkflow, fmt.Sprintf("no configured workflow named %q", req.Workflow))
			err.Workflows = names
			return empty, err
		}
	} else if _, ok := d.parker(); !ok {
		return empty, unsupported()
	}
	issue, err := d.readIssue(ctx, req.Issue)
	switch {
	case errors.Is(err, errNoIssue):
		return refuse(httpstate.CodeNotFound, "unknown issue "+req.Issue)
	case err != nil:
		return refuse(httpstate.CodeTrackerUnavailable, "cannot read the tracker: "+err.Error())
	}
	state := issue.Status.String()
	if req.ExpectState != "" && req.ExpectState != state {
		return refuse(httpstate.CodeStateChanged, fmt.Sprintf("issue is %s, not %s", state, req.ExpectState))
	}
	resp := httpstate.ActionResponse{
		Schema: httpstate.ActionSchema, Action: req.Action, Store: req.Store, Issue: req.Issue,
		Instance: strings.TrimSuffix(InstanceLockName(d.opts.Config), ".lock"), Machine: d.opts.Machine,
		DryRun: true, StateBefore: state, At: time.Now().UTC().Format(time.RFC3339),
	}
	running := false
	if loop, ok := d.loop.(loopControl); ok {
		running = loop.Running(req.Issue)
	}
	switch req.Action {
	case httpstate.ActionAdd:
		dryRun := true
		preview, err := d.enqueueLocked(ctx, httpstate.EnqueueRequest{Issue: req.Issue, Workflow: req.Workflow, DryRun: &dryRun}, "")
		switch {
		case errors.Is(err, httpstate.ErrEnqueueInvalid):
			return refuse(httpstate.CodeNotEligible, "the task must be open, unassigned and unblocked, with no other workflow label and a completion gate")
		case errors.Is(err, httpstate.ErrEnqueueUnavailable):
			return empty, unsupported()
		case err != nil:
			return refuse(httpstate.CodeTrackerUnavailable, "cannot check the task: "+err.Error())
		}
		label := "workflow label already present"
		if preview.WouldAddLabel {
			label = fmt.Sprintf("add the label of workflow %q", req.Workflow)
		}
		resp.StateAfter = state
		resp.Effects = []string{label, "dispatch on the next tick"}
	case httpstate.ActionRetry:
		switch {
		case running:
			return refuse(httpstate.CodeNotRetryable, "the run has not stopped yet")
		case !tracker.Unparkable(issue):
			return refuse(httpstate.CodeNotRetryable, "only a needs-human, deferred or lambe-parked issue can be retried; it is "+state)
		}
		resp.StateAfter = tracker.StatusOpen.String()
		resp.Effects = []string{
			"return to open; clear assignee, park and defer records",
			"reset the gate-error, gate-deferral and review-cycle counters",
			"dispatch on the next tick with the same attempt number",
		}
	case httpstate.ActionStop:
		if err := d.stoppable(issue); err != nil {
			return empty, err
		}
		resp.StateAfter = tracker.StatusNeedsHuman.String()
		resp.Effects = []string{"park as needs-human"}
		if board, ok := d.primary.(interface{ ParkStatus() (string, error) }); ok {
			status, err := board.ParkStatus()
			if err != nil {
				return refuse(httpstate.CodeUnsupported, err.Error())
			}
			resp.Effects = append(resp.Effects, fmt.Sprintf("set the board status to %q", status))
		}
		if issue.Status == tracker.StatusInProgress {
			resp.Effects = append(resp.Effects, "cancel the running agent on the next tick; workspace kept")
		}
	}
	return resp, nil
}

func (d *Daemon) stoppable(issue tracker.Issue) error {
	switch issue.Status {
	case tracker.StatusInProgress:
		if issue.Assignee != d.opts.Actor {
			return httpstate.NewActionError(httpstate.CodeNotOwner, fmt.Sprintf("the issue is claimed by %q, not this daemon", issue.Assignee))
		}
	case tracker.StatusOpen, tracker.StatusReady:
		if issue.Assignee != "" && issue.Assignee != d.opts.Actor {
			return httpstate.NewActionError(httpstate.CodeNotOwner, fmt.Sprintf("the issue is assigned to %q", issue.Assignee))
		}
		cfg := d.config()
		lanes := cfg.Labels
		if len(cfg.Workflows) > 0 {
			lanes = nil
			for _, w := range cfg.Workflows {
				lanes = append(lanes, w.Label)
			}
		}
		if len(lanes) > 0 && !slices.ContainsFunc(lanes, func(lane string) bool {
			return slices.ContainsFunc(issue.Labels, func(label string) bool { return strings.EqualFold(label, lane) })
		}) {
			quoted := make([]string, len(lanes))
			for i, lane := range lanes {
				quoted[i] = fmt.Sprintf("%q", lane)
			}
			return httpstate.NewActionError(httpstate.CodeNotStoppable, "the issue has no lambe workflow label; add one of "+strings.Join(quoted, ", ")+" to stop it")
		}
	default:
		return httpstate.NewActionError(httpstate.CodeNotStoppable, "nothing to stop: the issue is "+issue.Status.String())
	}
	return nil
}

var errNoIssue = errors.New("issue not found")

func (d *Daemon) readIssue(ctx context.Context, id string) (tracker.Issue, error) {
	issues, err := d.primary.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{id}, IncludeClosed: true})
	if err != nil {
		return tracker.Issue{}, err
	}
	for _, issue := range issues {
		// lambe's own attempt records are not tasks.
		if issue.ID == id && issue.Metadata[tracker.MetaKind] == "" {
			return issue, nil
		}
	}
	return tracker.Issue{}, errNoIssue
}

func (d *Daemon) parker() (tracker.Parker, bool) {
	p, ok := d.primary.(tracker.Parker)
	return p, ok
}

// supervises reports whether name is the configured name of d's task store.
func (d *Daemon) supervises(name string) bool {
	trackers := d.config().Trackers
	return len(trackers) > 0 && trackers[0].Name == name
}

func actionsOff() *httpstate.ActionError {
	return httpstate.NewActionError(httpstate.CodeUnsupported, "operator actions are off; set stateapi.actions: true")
}

func unknownStore(name string) *httpstate.ActionError {
	return httpstate.NewActionError(httpstate.CodeNotFound, fmt.Sprintf("this daemon supervises no store named %q", name))
}

func unsupported() *httpstate.ActionError {
	return httpstate.NewActionError(httpstate.CodeUnsupported, "this tracker or daemon mode cannot do that")
}

func unknownOutcome(doing string, err error) *httpstate.ActionError {
	e := httpstate.NewActionError(httpstate.CodeUnknownOutcome, fmt.Sprintf("could not %s: %v; resend with the same key", doing, err))
	e.Outcome = httpstate.OutcomeUnknown
	return e
}

// appendAudit appends one line durably to the state directory's action log.
func appendAudit(stateDir string, line auditLine) error {
	line.Time = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(stateDir, actionsLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- daemon state directory
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
