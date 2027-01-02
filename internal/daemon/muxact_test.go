package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// storeTracker is a parkTestTracker that claims as its store's own actor.
type storeTracker struct {
	*parkTestTracker
	actor string
}

func (tr *storeTracker) Claim(ctx context.Context, id string) (tracker.Issue, error) {
	if _, err := tr.parkTestTracker.Claim(ctx, id); err != nil {
		return tracker.Issue{}, err
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	issue := tr.issues[id]
	issue.Assignee = tr.actor
	tr.issues[id] = issue
	return issue, nil
}

func (tr *storeTracker) status(id string) tracker.Status {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.issues[id].Status
}

func (tr *storeTracker) fail(err error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.dispatchErr = err
}

// muxActionRig is an actionRig whose daemon supervises stores a, b and c, and
// a store "plain" that cannot park, as a command store cannot. Its requests
// carry the token of store a.
type muxActionRig struct {
	*actionRig
	stores map[string]*storeTracker
	plain  *enqueueTestTracker
	down   atomic.Pointer[string] // the store that cannot be opened
}

func startTestMux(t *testing.T, opts MuxOptions) (context.CancelFunc, <-chan error) {
	t.Helper()
	m, err := NewMux(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	t.Cleanup(cancel)
	return cancel, done
}

func newMuxActionRig(t *testing.T) *muxActionRig {
	t.Helper()
	base := buildActionRig(t, nil, "")
	r := &muxActionRig{
		actionRig: base, stores: map[string]*storeTracker{},
		plain: &enqueueTestTracker{fakeTracker: newFakeTracker()},
	}
	base.cfg.Actor = "me"
	base.cfg.Multiplex = config.Multiplex{Enable: true, MaxWorkers: 4, IdlePoll: time.Second}
	base.cfg.Trackers = nil
	for _, name := range []string{"a", "b", "c", "plain"} {
		base.cfg.Trackers = append(base.cfg.Trackers, config.Tracker{Name: name, Type: "repo", Path: t.TempDir()})
		if name != "plain" {
			r.stores[name] = &storeTracker{parkTestTracker: newParkTestTracker(), actor: "me/" + name}
		}
	}
	base.cfg.UseWorkflow(base.opts.WorkflowPath)
	wire := base.opts.Wire
	base.mux = &MuxOptions{
		Options: base.opts,
		WireStore: func(one *config.Config) func(*Assembly) error {
			return func(a *Assembly) error {
				if err := wire(a); err != nil {
					return err
				}
				a.Trackers = []tracker.Tracker{r.plain}
				if store, ok := r.stores[one.Store]; ok {
					a.Trackers = []tracker.Tracker{store}
				}
				return nil
			}
		},
		Preflight: func(one *config.Config) error {
			if down := r.down.Load(); down != nil && *down == one.Store {
				return errors.New("no gate")
			}
			return nil
		},
	}
	return r
}

// begin starts the daemon and waits until every store is open or down.
func (r *muxActionRig) begin() {
	r.t.Helper()
	r.start()
	r.settle()
}

func (r *muxActionRig) settle() {
	r.t.Helper()
	eventually(r.t, time.Minute, func() bool {
		snap, _, _ := ReadLive(LivePath(r.opts.StateDir, r.cfg))
		return len(snap.Stores) == len(r.cfg.Trackers) && !slices.ContainsFunc(snap.Stores, func(s LiveStore) bool {
			down := r.down.Load()
			return (s.State == StoreDown) != (down != nil && *down == s.Name) || s.State == StoreStarting
		})
	})
}

func (r *muxActionRig) setDown(name string) { r.down.Store(&name) }

// auditLines returns the audit log as store/issue/action/phase.
func (r *muxActionRig) auditLines() []string {
	r.t.Helper()
	file, err := os.Open(filepath.Join(r.opts.StateDir, actionsLog))
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var out []string
	for scan := bufio.NewScanner(file); scan.Scan(); {
		var line auditLine
		if err := json.Unmarshal(scan.Bytes(), &line); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, strings.Join([]string{line.Store, line.Issue, line.Action, line.Phase}, "/"))
	}
	return out
}

func parked(id string) tracker.Issue {
	return tracker.Issue{ID: id, Title: id, Status: tracker.StatusNeedsHuman, Labels: []string{"lambe:repo"}}
}

func retryIn(store, id string) httpstate.ActionRequest {
	return httpstate.ActionRequest{Action: httpstate.ActionRetry, Issue: id, Store: store}
}

// The whole add, stop, restart, retry life works on one store, whose token
// the client uses without naming a store, and never touches another store's
// task with the same ID.
func TestMuxActionsStopRestartRetry(t *testing.T) {
	t.Parallel()
	r := newMuxActionRig(t)
	r.stores["a"].put(tracker.Issue{ID: "act-1", Title: "Test", Status: tracker.StatusOpen})
	r.stores["b"].put(parked("act-1"))
	r.begin()
	stopRestartRetry(t, r.actionRig, "act-1")
	if a := r.stores["a"]; a.parks != 1 || a.unparks != 1 || a.writes != 1 {
		t.Errorf("store a writes: %d parks, %d unparks, %d labels", a.parks, a.unparks, a.writes)
	}
	if b := r.stores["b"]; b.parks+b.unparks+b.writes != 0 || b.status("act-1") != tracker.StatusNeedsHuman {
		t.Errorf("store b was changed: %+v", b.issues["act-1"])
	}
	for _, line := range r.auditLines() {
		if !strings.HasPrefix(line, "a/act-1/") {
			t.Errorf("audit line %s, want store a", line)
		}
	}
}

func TestMuxActionsChooseTheStore(t *testing.T) {
	t.Parallel()
	r := newMuxActionRig(t)
	for _, id := range []string{"only-b", "named-b", "shared", "key-1", "key-2"} {
		r.stores["b"].put(parked(id))
	}
	r.stores["a"].put(parked("only-a"))
	r.stores["c"].put(parked("shared"))
	r.stores["b"].put(tracker.Issue{ID: "theirs", Status: tracker.StatusInProgress, Assignee: "me/a"})
	r.stores["b"].put(tracker.Issue{ID: "new", Status: tracker.StatusOpen})
	r.plain.issues["cmd"] = parked("cmd")
	r.begin()
	const anyStore = httpstate.AnyStore
	conflict, unprocessable := http.StatusConflict, http.StatusUnprocessableEntity

	// Without a store the token decides, so b's task is unknown to a.
	r.refused(retryIn("", "only-b"), "", http.StatusNotFound, httpstate.CodeNotFound)
	status, preview, refused := r.send(retryIn(anyStore, "only-b"), "")
	if status != http.StatusOK || preview.Store != "b" || preview.Applied || r.stores["b"].unparks != 0 {
		t.Fatalf("preview = %d %+v %+v", status, preview, refused)
	}
	applied := r.mustApply(retryIn(anyStore, "only-b"), "k-only")
	if applied.Store != "b" || applied.Instance != preview.Instance || r.nextRun().Issue.ID != "only-b" {
		t.Fatalf("applied = %+v", applied)
	}
	if got := r.mustApply(retryIn("b", "named-b"), "k-named"); got.Store != "b" || r.nextRun().Issue.ID != "named-b" {
		t.Fatalf("named = %+v", got)
	}
	add := httpstate.ActionRequest{Action: httpstate.ActionAdd, Issue: "new", Workflow: "Repo tasks", Store: anyStore}
	if got := r.mustApply(add, "k-add"); got.Store != "b" || r.nextRun().Issue.ID != "new" {
		t.Fatalf("add = %+v", got)
	}
	stop := httpstate.ActionRequest{Action: httpstate.ActionStop, Issue: "new", Store: anyStore, ExpectState: "in_progress"}
	r.mustApply(stop, "k-stop")
	r.awaitCancel()

	// The checks are the chosen store's.
	stale := retryIn(anyStore, "key-1")
	stale.ExpectState = "open"
	r.refused(stale, "k-stale", conflict, httpstate.CodeStateChanged)
	r.refused(httpstate.ActionRequest{Action: httpstate.ActionStop, Issue: "theirs", Store: anyStore}, "k-theirs", unprocessable, httpstate.CodeNotOwner)
	r.refused(retryIn(anyStore, "cmd"), "k-cmd", unprocessable, httpstate.CodeUnsupported)
	r.refused(retryIn(anyStore, "nowhere"), "k-none", http.StatusNotFound, httpstate.CodeNotFound)
	r.refused(retryIn("nope", "only-a"), "k-nope", http.StatusNotFound, httpstate.CodeNotFound)

	// A shared ID needs a name.
	got := r.refused(retryIn(anyStore, "shared"), "k-shared", http.StatusBadRequest, httpstate.CodeBadRequest)
	if !strings.Contains(got.Message, "b, c") || got.Outcome != httpstate.OutcomeNotApplied {
		t.Errorf("ambiguous = %+v, want both stores named", got)
	}
	if r.stores["b"].status("shared") != tracker.StatusNeedsHuman || r.stores["c"].status("shared") != tracker.StatusNeedsHuman {
		t.Fatal("an ambiguous action wrote")
	}
	r.mustApply(retryIn("c", "shared"), "k-shared")
	if r.nextRun(); r.stores["b"].status("shared") != tracker.StatusNeedsHuman {
		t.Fatal("the other store's task was retried")
	}

	// A key is remembered across stores and restarts, even if its task ID has
	// appeared in another store since.
	first := r.mustApply(retryIn(anyStore, "key-1"), "k-1")
	r.stores["a"].put(parked("key-1"))
	r.restart()
	r.settle()
	replay := r.mustApply(retryIn(anyStore, "key-1"), "k-1")
	if !replay.Replayed || replay.ReceiptID != first.ReceiptID || replay.Store != "b" {
		t.Fatalf("replay = %+v, want %+v", replay, first)
	}
	r.refused(retryIn(anyStore, "only-a"), "k-1", conflict, httpstate.CodeIdempotencyConflict)

	lines := r.auditLines()
	for _, want := range []string{
		"b/only-b/retry/attempt", "b/only-b/retry/ok", "b/theirs/stop/error",
		"/shared/retry/attempt", "/shared/retry/error", "c/shared/retry/ok", "nope/only-a/retry/error",
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("audit log lacks %s: %v", want, lines)
		}
	}
	r.stop()
}

func TestMuxActionsWithAStoreDown(t *testing.T) {
	t.Parallel()
	r := newMuxActionRig(t)
	for _, id := range []string{"b-1", "b-2"} {
		r.stores["b"].put(parked(id))
	}
	r.stores["c"].put(parked("c-1"))
	r.stores["c"].failAfter = true // the reply to its first write is lost
	r.begin()
	const unavailable = http.StatusServiceUnavailable
	r.refused(retryIn("c", "c-1"), "k-c", unavailable, httpstate.CodeUnknownOutcome)
	r.setDown("c")
	r.restart()
	r.settle()

	got := r.refused(retryIn("c", "c-1"), "k-2", unavailable, httpstate.CodeDaemonUnavailable)
	if !strings.Contains(got.Message, "no gate") {
		t.Errorf("message = %q, want the reason the store is down", got.Message)
	}
	// Not "not_found": the task may be in the store that is down.
	r.refused(retryIn(httpstate.AnyStore, "c-1"), "", unavailable, httpstate.CodeDaemonUnavailable)
	// A resent key stays with its store, whoever else has the ID now.
	r.stores["b"].put(parked("c-1"))
	r.refused(retryIn(httpstate.AnyStore, "c-1"), "k-c", unavailable, httpstate.CodeDaemonUnavailable)
	if r.stores["b"].unparks != 0 {
		t.Fatal("a resent action moved to another store")
	}
	if got := r.mustApply(retryIn(httpstate.AnyStore, "b-1"), "k-b"); got.Store != "b" {
		t.Fatalf("other store = %+v", got)
	}

	// An open store that cannot be read might have the ID too.
	r.stores["a"].fail(errors.New("tracker down"))
	r.refused(retryIn(httpstate.AnyStore, "b-2"), "k-3", unavailable, httpstate.CodeTrackerUnavailable)
	r.mustApply(retryIn("b", "b-2"), "k-3")
	r.stop()
}

func TestMuxActionsNeedTheirOwnOptIn(t *testing.T) {
	t.Parallel()
	r := newMuxActionRig(t)
	r.cfg.StateAPI.Actions = false
	r.stores["a"].put(parked("a-1"))
	r.begin()
	for _, store := range []string{"", "a", "b", "nope", httpstate.AnyStore} {
		for _, key := range []string{"", "k"} {
			r.refused(retryIn(store, "a-1"), key, http.StatusUnprocessableEntity, httpstate.CodeUnsupported)
		}
	}
	r.stop()
}

// A daemon with one store takes its name, and refuses any other.
func TestActionsStoreNameOnASingleStore(t *testing.T) {
	t.Parallel()
	tr := newParkTestTracker()
	tr.put(parked("act-1"))
	r := newActionRig(t, tr, t.TempDir())
	r.refused(retryIn("other", "act-1"), "k", http.StatusNotFound, httpstate.CodeNotFound)
	for _, store := range []string{"", "local", httpstate.AnyStore} {
		if status, resp, refused := r.send(retryIn(store, "act-1"), ""); status != http.StatusOK || resp.Store != "" {
			t.Errorf("store %q = %d %+v %+v", store, status, resp, refused)
		}
	}
	r.stop()
}
