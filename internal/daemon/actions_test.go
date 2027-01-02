package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// parkTestTracker adds the park capability to the enqueue fake. failBefore
// stands for a write that never happened and failAfter for a lost reply.
type parkTestTracker struct {
	*enqueueTestTracker
	parks, unparks        int
	failBefore, failAfter bool
}

func newParkTestTracker() *parkTestTracker {
	return &parkTestTracker{enqueueTestTracker: &enqueueTestTracker{fakeTracker: newFakeTracker()}}
}

func (tr *parkTestTracker) put(issue tracker.Issue) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.issues[issue.ID] = issue
}

func (tr *parkTestTracker) change(id, receipt string, count *int, edit func(*tracker.Issue)) error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.failBefore {
		tr.failBefore = false
		return errors.New("tracker down")
	}
	issue := tr.issues[id]
	if issue.Metadata[tracker.MetaActionReceipt] != receipt {
		edit(&issue)
		meta := map[string]string{tracker.MetaActionReceipt: receipt}
		if issue.Status == tracker.StatusNeedsHuman {
			meta["lambe_needs_human_reason"] = "stopped"
		}
		issue.Metadata = meta
		tr.issues[id] = issue
		*count++
	}
	if tr.failAfter {
		tr.failAfter = false
		return errors.New("tracker reply lost")
	}
	return nil
}

// Release refuses a parked issue, as both real trackers do.
func (tr *parkTestTracker) Release(ctx context.Context, id string) error {
	tr.mu.Lock()
	status := tr.issues[id].Status
	tr.mu.Unlock()
	if status != tracker.StatusInProgress {
		return tracker.ErrNotOwner
	}
	return tr.fakeTracker.Release(ctx, id)
}

func (tr *parkTestTracker) Park(_ context.Context, id, _, receipt string) error {
	return tr.change(id, receipt, &tr.parks, func(i *tracker.Issue) { i.Status = tracker.StatusNeedsHuman })
}

func (tr *parkTestTracker) Unpark(_ context.Context, id, receipt string) error {
	return tr.change(id, receipt, &tr.unparks, func(i *tracker.Issue) { i.Status, i.Assignee = tracker.StatusOpen, "" })
}

func (tr *parkTestTracker) HasActionReceipt(_ context.Context, id, receipt string) (bool, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.issues[id].Metadata[tracker.MetaActionReceipt] == receipt, nil
}

// actionRig is one daemon over a tracker with a runner that holds every turn
// open until the daemon cancels it.
type actionRig struct {
	t        *testing.T
	cfg      *config.Config
	opts     Options
	mux      *MuxOptions // set for a multiplexed daemon; desc is its first store
	started  chan symphony.TurnRequest
	canceled chan string
	cancel   context.CancelFunc
	done     <-chan error
	desc     StateAPIDescriptor
}

func newActionRig(t *testing.T, tr tracker.Tracker, trackerDir string) *actionRig {
	t.Helper()
	r := buildActionRig(t, tr, trackerDir)
	r.start()
	return r
}

// buildActionRig is newActionRig without the start.
func buildActionRig(t *testing.T, tr tracker.Tracker, trackerDir string) *actionRig {
	t.Helper()
	stateDir, gateDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(gateDir, "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(gateDir, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\nagent:\n  max_concurrent_agents: 4\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := stateAPIConfig(trackerDir, true)
	cfg.Supervisor.TickSeconds = 1
	cfg.StateAPI.Actions = true
	cfg.Workflows = []config.NamedWorkflow{{Name: "Repo tasks", Label: "lambe:repo", GateDir: gateDir, Path: workflow}}
	r := &actionRig{t: t, cfg: cfg, started: make(chan symphony.TurnRequest, 16), canceled: make(chan string, 16)}
	r.opts = testDaemonOptions(stateDir, cfg, nil)
	r.opts.WorkflowPath = workflow
	r.opts.Wire = func(a *Assembly) error {
		a.Trackers = []tracker.Tracker{tr}
		a.Runner = daemonTurnFunc(func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
			r.started <- req
			<-ctx.Done()
			r.canceled <- req.Issue.ID
			return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
		})
		return nil
	}
	return r
}

func (r *actionRig) start() {
	r.t.Helper()
	cfg := r.cfg
	if r.mux != nil {
		r.cancel, r.done = startTestMux(r.t, *r.mux)
		cfg = cfg.Stores(os.Hostname)[0]
	} else {
		r.cancel, r.done = startTestDaemon(r.t, r.opts)
	}
	r.desc = waitForDescriptor(r.t, StateAPIPath(r.opts.StateDir, cfg), time.Minute)
}

func (r *actionRig) stop() {
	r.t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil && !errors.Is(err, context.Canceled) {
			r.t.Fatalf("daemon stopped with %v", err)
		}
	case <-time.After(time.Minute):
		r.t.Fatal("daemon did not stop")
	}
}

func (r *actionRig) restart() {
	r.t.Helper()
	r.stop()
	// The old descriptor is gone with the old life.
	r.start()
}

func (r *actionRig) send(req httpstate.ActionRequest, key string) (int, httpstate.ActionResponse, httpstate.ActionError) {
	r.t.Helper()
	req.Schema = httpstate.ActionSchema
	dryRun := key == ""
	req.DryRun = &dryRun
	body, err := json.Marshal(req)
	if err != nil {
		r.t.Fatal(err)
	}
	h, err := http.NewRequestWithContext(r.t.Context(), http.MethodPost, "http://"+r.desc.Addr+"/api/v1/actions", strings.NewReader(string(body)))
	if err != nil {
		r.t.Fatal(err)
	}
	h.Header.Set("Authorization", "Bearer "+r.desc.BearerToken)
	if key != "" {
		h.Header.Set("Idempotency-Key", key)
	}
	h.Close = true
	resp, err := http.DefaultClient.Do(h)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var ok httpstate.ActionResponse
	var refused httpstate.ActionError
	var into any = &ok
	if resp.StatusCode != http.StatusOK {
		into = &refused
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		r.t.Fatal(err)
	}
	return resp.StatusCode, ok, refused
}

func (r *actionRig) mustApply(req httpstate.ActionRequest, key string) httpstate.ActionResponse {
	r.t.Helper()
	status, resp, refused := r.send(req, key)
	if status != http.StatusOK || !resp.Applied {
		r.t.Fatalf("%s %s: status %d, %+v, %+v", req.Action, req.Issue, status, resp, refused)
	}
	return resp
}

func (r *actionRig) refused(req httpstate.ActionRequest, key string, status int, code string) httpstate.ActionError {
	r.t.Helper()
	got, resp, refused := r.send(req, key)
	if got != status || refused.Code != code {
		r.t.Fatalf("%s %s: status %d %+v %+v, want %d %s", req.Action, req.Issue, got, resp, refused, status, code)
	}
	return refused
}

func (r *actionRig) nextRun() symphony.TurnRequest {
	r.t.Helper()
	select {
	case req := <-r.started:
		return req
	case <-time.After(2 * time.Minute):
		r.t.Fatal("no run was dispatched")
		return symphony.TurnRequest{}
	}
}

func (r *actionRig) awaitCancel() {
	r.t.Helper()
	select {
	case <-r.canceled:
	case <-time.After(2 * time.Minute):
		r.t.Fatal("the run was not canceled")
	}
}

// quiet fails if anything is dispatched over a few ticks.
func (r *actionRig) quiet() {
	r.t.Helper()
	select {
	case req := <-r.started:
		r.t.Fatalf("unexpected dispatch of %s (attempt %d)", req.Issue.ID, req.Attempt)
	case <-time.After(3 * time.Second):
	}
}

// retryWhenStopped resends a retry until the canceled worker has wound down.
func (r *actionRig) retryWhenStopped(id, key string) {
	r.t.Helper()
	eventually(r.t, time.Minute, func() bool {
		status, _, _ := r.send(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: id}, key)
		return status == http.StatusOK
	})
}

// stopRestartRetry parks a running issue, restarts the daemon and retries it.
func stopRestartRetry(t *testing.T, r *actionRig, id string) {
	t.Helper()
	add := httpstate.ActionRequest{Action: httpstate.ActionAdd, Issue: id, Workflow: "Repo tasks"}
	if status, preview, refused := r.send(add, ""); status != http.StatusOK || preview.Applied || preview.StateBefore != "open" {
		t.Fatalf("add preview = %d %+v %+v", status, preview, refused)
	}
	r.quiet()
	r.mustApply(add, "add-1")
	first := r.nextRun()

	stop := httpstate.ActionRequest{Action: httpstate.ActionStop, Issue: id, Reason: "wrong branch", ExpectState: "in_progress"}
	status, preview, refused := r.send(stop, "")
	if status != http.StatusOK || preview.Applied || !preview.DryRun || preview.StateAfter != "needs-human" || preview.ReceiptID != "" || len(preview.Effects) != 2 {
		t.Fatalf("stop preview = %d %+v %+v", status, preview, refused)
	}
	r.refused(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: id}, "", http.StatusUnprocessableEntity, httpstate.CodeNotRetryable)
	applied := r.mustApply(stop, "stop-1")
	if applied.StateBefore != "in_progress" || applied.StateAfter != "needs-human" || applied.Replayed || applied.ReceiptID == "" {
		t.Fatalf("stop = %+v", applied)
	}
	r.awaitCancel()
	r.quiet()

	r.restart()
	r.quiet()
	replay := r.mustApply(stop, "stop-1")
	if !replay.Replayed || replay.ReceiptID != applied.ReceiptID || replay.At != applied.At {
		t.Fatalf("replay after restart = %+v, want %+v", replay, applied)
	}
	r.refused(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: id}, "stop-1", http.StatusConflict, httpstate.CodeIdempotencyConflict)
	r.refused(stop, "stop-2", http.StatusConflict, httpstate.CodeStateChanged)

	r.retryWhenStopped(id, "retry-1")
	second := r.nextRun()
	if second.Issue.ID != id || second.Attempt != first.Attempt {
		t.Fatalf("retried run = %s attempt %d, want %s attempt %d", second.Issue.ID, second.Attempt, id, first.Attempt)
	}
	r.quiet()
	if !r.mustApply(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: id}, "retry-1").Replayed {
		t.Fatal("resent retry was not a replay")
	}
	r.quiet()
	r.stop()
}

func TestActionsStopRestartRetry(t *testing.T) {
	t.Parallel()
	tr := newParkTestTracker()
	tr.put(tracker.Issue{ID: "act-1", Title: "Test", Status: tracker.StatusOpen})
	r := newActionRig(t, tr, t.TempDir())
	stopRestartRetry(t, r, "act-1")
	if tr.parks != 1 || tr.unparks != 1 || tr.writes != 1 {
		t.Fatalf("tracker writes: %d parks, %d unparks, %d labels", tr.parks, tr.unparks, tr.writes)
	}
	data, err := os.ReadFile(filepath.Join(r.opts.StateDir, actionsLog))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(r.opts.StateDir, actionsLog))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("audit mode = %v, %v", info.Mode(), err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var phases []string
	var stopReceipt string
	stopLines := 0
	for _, line := range lines {
		var got auditLine
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		phases = append(phases, got.Action+"/"+got.Phase)
		if got.Action == "stop" && got.IdempotencyKey == "stop-1" {
			if got.StopReason != "wrong branch" || got.Receipt == "" {
				t.Errorf("stop audit line = %+v, want key stop-1 and reason wrong branch", got)
			}
			if stopReceipt == "" {
				stopReceipt = got.Receipt
			} else if got.Receipt != stopReceipt {
				t.Errorf("stop receipt = %q, want %q", got.Receipt, stopReceipt)
			}
			stopLines++
		}
	}
	if stopLines != 2 {
		t.Fatalf("stop-1 audit lines = %d, want exactly attempt+ok without replay duplicates: %v", stopLines, phases)
	}
	if want := "add/attempt add/ok stop/attempt stop/ok"; len(phases) < 4 || strings.Join(phases[:4], " ") != want {
		t.Fatalf("audit = %v, want prefix %s", phases, want)
	}
}

func TestActionsOnRealBeads(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 for real tracker")
	}
	dir := t.TempDir()
	tr, err := tracker.NewLocal("", dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The default wiring does this; the rig replaces that wiring.
	hub, err := gate.NewBdHub("", dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.EnsureNeedsHumanStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	issue, err := tr.EnsureIssue(t.Context(), "act", tracker.IssueSpec{Title: "operator actions", Priority: 2})
	if err != nil {
		t.Fatal(err)
	}
	stopRestartRetry(t, newActionRig(t, tr, dir), issue.ID)
}

// A retried issue keeps its attempt number even after its checkpoint is gone.
func TestActionsRetryKeepsAttemptWithoutCheckpoint(t *testing.T) {
	t.Parallel()
	tr := newParkTestTracker()
	tr.put(tracker.Issue{ID: "act-1", Title: "Test", Status: tracker.StatusNeedsHuman, Labels: []string{"lambe:repo"}})
	for n := 1; n <= 3; n++ {
		if err := tr.PutAttempt(t.Context(), tracker.Attempt{SessionID: "act-1", Number: n}); err != nil {
			t.Fatal(err)
		}
	}
	r := newActionRig(t, tr, t.TempDir())
	r.quiet()
	r.mustApply(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: "act-1"}, "retry-1")
	if got := r.nextRun(); got.Attempt != 3 {
		t.Fatalf("attempt = %d, want 3", got.Attempt)
	}
	r.quiet()
	r.stop()
}

func TestActionsReconcileAndRefuse(t *testing.T) {
	t.Parallel()
	tr := newParkTestTracker()
	for _, id := range []string{"a", "b", "c"} {
		tr.put(tracker.Issue{ID: id, Title: id, Status: tracker.StatusOpen})
	}
	// Labeled for a workflow the daemon dispatches, but parked by nobody yet.
	for _, id := range []string{"a", "b", "c"} {
		tr.put(tracker.Issue{ID: id, Title: id, Status: tracker.StatusInProgress, Assignee: "lambe@test", Labels: []string{"lambe:repo"}})
	}
	tr.put(tracker.Issue{ID: "other", Status: tracker.StatusInProgress, Assignee: "lambe@elsewhere"})
	tr.put(tracker.Issue{ID: "bare", Status: tracker.StatusOpen})
	r := newActionRig(t, tr, t.TempDir())
	stop := func(id string) httpstate.ActionRequest {
		return httpstate.ActionRequest{Action: httpstate.ActionStop, Issue: id}
	}
	r.refused(stop("missing"), "k0", http.StatusNotFound, httpstate.CodeNotFound)
	r.refused(stop("other"), "k1", http.StatusUnprocessableEntity, httpstate.CodeNotOwner)
	bare := r.refused(stop("bare"), "k2", http.StatusUnprocessableEntity, httpstate.CodeNotStoppable)
	if !strings.Contains(bare.Message, `"lambe:repo"`) {
		t.Errorf("not_stoppable message = %q, want the configured workflow label named", bare.Message)
	}
	got := r.refused(httpstate.ActionRequest{Action: httpstate.ActionAdd, Issue: "bare", Workflow: "nope"}, "k3", http.StatusUnprocessableEntity, httpstate.CodeUnknownWorkflow)
	if len(got.Workflows) != 1 || got.Workflows[0] != "Repo tasks" {
		t.Fatalf("workflows = %v", got.Workflows)
	}

	// A crash between the receipt and the tracker write.
	tr.failBefore = true
	if got := r.refused(stop("a"), "lost", http.StatusServiceUnavailable, httpstate.CodeUnknownOutcome); got.Outcome != httpstate.OutcomeUnknown {
		t.Fatalf("outcome = %q", got.Outcome)
	}
	r.restart()
	r.mustApply(stop("a"), "lost")
	// A reply lost after the write: the resend must not write twice.
	tr.failAfter = true
	r.refused(stop("b"), "reply", http.StatusServiceUnavailable, httpstate.CodeUnknownOutcome)
	r.mustApply(stop("b"), "reply")
	if tr.parks != 2 {
		t.Fatalf("parks = %d, want 2", tr.parks)
	}

	// An unwritable audit log blocks the action.
	log := filepath.Join(r.opts.StateDir, actionsLog)
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o700); err != nil {
		t.Fatal(err)
	}
	r.refused(stop("c"), "blocked", http.StatusServiceUnavailable, httpstate.CodeDaemonUnavailable)
	if tr.parks != 2 {
		t.Fatalf("an unaudited action wrote: parks = %d", tr.parks)
	}
	r.stop()
}

func TestActionsUnsupportedWithoutPark(t *testing.T) {
	t.Parallel()
	tr := &enqueueTestTracker{fakeTracker: newFakeTracker()}
	tr.issues["a"] = tracker.Issue{ID: "a", Status: tracker.StatusNeedsHuman}
	r := newActionRig(t, tr, t.TempDir())
	r.refused(httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: "a"}, "k", http.StatusUnprocessableEntity, httpstate.CodeUnsupported)
	r.stop()
}

func TestActionsNeedTheirOwnOptIn(t *testing.T) {
	d := &Daemon{}
	d.cfg.Store(stateAPIConfig(t.TempDir(), true))
	_, err := d.act(t.Context(), httpstate.ActionRequest{Action: httpstate.ActionStop, Issue: "x"}, "")
	var refused *httpstate.ActionError
	if !errors.As(err, &refused) || refused.Code != httpstate.CodeUnsupported {
		t.Fatalf("act = %v, want unsupported", err)
	}
}
