package symphony

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// orchTracker is the native-state fake with recorded claims and ID reads. It
// honors context cancellation on writes, as the process-backed adapters do.
type orchTracker struct {
	nativeStateTracker

	mu         sync.Mutex
	claims     []string
	idReads    int
	refreshErr error
	deferred   int
}

func (o *orchTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	if len(q.Statuses) == 0 {
		o.mu.Lock()
		o.idReads++
		err := o.refreshErr
		o.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	return o.nativeStateTracker.Dispatchable(ctx, q)
}

func (o *orchTracker) Claim(ctx context.Context, id string) (tracker.Issue, error) {
	o.mu.Lock()
	o.claims = append(o.claims, id)
	o.mu.Unlock()
	return o.nativeStateTracker.Claim(ctx, id)
}

func (o *orchTracker) Defer(ctx context.Context, _ string, _ time.Time, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.deferred++
	return nil
}

func orchIssue(id string) tracker.Issue {
	return tracker.Issue{ID: id, Identifier: id, Title: "Work " + id, State: "Todo", Dispatchable: true}
}

// orchFixture runs the Symphony profile over the given issues with front
// matter fm. Retries never fall due unless the test calls orchMakeDue.
func orchFixture(t *testing.T, fm string, issues []tracker.Issue, steps ...func(TurnRequest) TurnResult) (*fixture, *orchTracker) {
	t.Helper()
	f := newFixture(t, "", steps...)
	enableSymphonyFixture(f)
	delete(f.tr.issues, "i-1")
	for _, issue := range issues {
		f.tr.issues[issue.ID] = issue
	}
	orchWorkflow(t, f, fm)
	tr := &orchTracker{nativeStateTracker: nativeStateTracker{f.tr}}
	f.loop.Tracker = tr
	f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
	f.loop.ContinuationDelay = time.Hour
	return f, tr
}

func orchWorkflow(t *testing.T, f *fixture, fm string) {
	t.Helper()
	if err := os.WriteFile(f.wfPath, []byte("---\n"+fm+"\n---\nWork on {{ issue.identifier }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loader.Reload(); err != nil {
		t.Fatal(err)
	}
}

// orchTick advances the scheduler without waiting for its workers.
func orchTick(t *testing.T, f *fixture) {
	t.Helper()
	if err := f.loop.Loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func orchWait(t *testing.T, f *fixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.loop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func orchReceive(t *testing.T, ch <-chan TurnRequest) TurnRequest {
	t.Helper()
	select {
	case req := <-ch:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("no turn started")
		return TurnRequest{}
	}
}

// orchRetry returns the queued retry for id, leaving it queued.
func orchRetry(t *testing.T, f *fixture, id string) Retry {
	t.Helper()
	q := f.loop.retries
	q.mu.Lock()
	defer q.mu.Unlock()
	i := slices.IndexFunc(q.items, func(r Retry) bool { return r.IssueID == id })
	if i < 0 {
		t.Fatalf("no retry queued for %s: %+v", id, q.items)
	}
	return q.items[i]
}

// orchMakeDue brings every queued retry forward to now.
func orchMakeDue(f *fixture) {
	q := f.loop.retries
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		q.items[i].At = time.Now()
	}
}

func orchSetIssue(f *fixture, id string, change func(*tracker.Issue)) {
	f.tr.mu.Lock()
	defer f.tr.mu.Unlock()
	issue := f.tr.issues[id]
	change(&issue)
	f.tr.issues[id] = issue
}

// orchBlocking reports each turn and holds it until its context ends or
// release yields a result.
func orchBlocking(release <-chan TurnResult) (turnFunc, <-chan TurnRequest) {
	started := make(chan TurnRequest, 16)
	return func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		started <- req
		select {
		case res := <-release:
			return res, nil
		case <-ctx.Done():
			return TurnResult{Exit: TurnCanceled}, ctx.Err()
		}
	}, started
}

// §17.4: dispatch sort order is priority then oldest creation time (§8.2).
func TestSpec17_4DispatchSortOrder(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var issues []tracker.Issue
	add := func(id string, priority int, created time.Time) {
		issue := orchIssue(id)
		issue.Priority, issue.CreatedAt = priority, created
		issues = append(issues, issue)
	}
	add("a-null-oldest", 0, base.Add(-time.Hour))
	add("b-five", 5, base)
	add("c-negative", -1, base.Add(time.Minute))
	add("d-low", 4, base.Add(-time.Hour))
	add("e-undated", 1, time.Time{})
	add("g-tie", 1, base)
	add("f-tie", 1, base)
	add("h-newer", 1, base.Add(time.Second))
	add("i-two", 2, base.Add(-time.Hour))
	f, tr := orchFixture(t, "agent: {max_concurrent_agents: 20}", issues)
	orchTick(t, f)
	want := []string{"f-tie", "g-tie", "h-newer", "e-undated", "i-two", "d-low", "a-null-oldest", "b-five", "c-negative"}
	if !slices.Equal(tr.claims, want) {
		t.Errorf("dispatch order = %v\nwant %v", tr.claims, want)
	}
}

// §17.4: dispatchable=false issues are not eligible, required labels match
// case-insensitively, and §8.2's other candidate rules hold.
func TestSpec17_4DispatchEligibility(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*tracker.Issue)
		want   bool
	}{
		"labels in another case":     {func(i *tracker.Issue) { i.Labels = []string{" READY ", "Agent", "extra"} }, true},
		"dispatchable=false":         {func(i *tracker.Issue) { i.Dispatchable = false }, false},
		"one required label missing": {func(i *tracker.Issue) { i.Labels = []string{"ready"} }, false},
		"label only as a substring":  {func(i *tracker.Issue) { i.Labels = []string{"ready", "agents"} }, false},
		"no title":                   {func(i *tracker.Issue) { i.Title = "" }, false},
		"no identifier":              {func(i *tracker.Issue) { i.Identifier = "" }, false},
		"active and terminal state":  {func(i *tracker.Issue) { i.State = "Doing" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issue := orchIssue("x")
			issue.Labels = []string{"ready", "agent"}
			tc.change(&issue)
			f, tr := orchFixture(t, "tracker: {required_labels: [Ready, ' AGENT ']}", []tracker.Issue{issue})
			f.loop.TerminalStates = []tracker.State{"Done", "doing"}
			orchTick(t, f)
			if got := len(tr.claims) == 1; got != tc.want {
				t.Errorf("claimed %v, want eligible = %v", tr.claims, tc.want)
			}
		})
	}
}

// §17.4: active-state refresh updates the running entry, and reconciliation
// with no running issues is a no-op.
func TestSpec17_4ActiveRefreshUpdatesRunningState(t *testing.T) {
	t.Parallel()
	doing := orchIssue("b")
	doing.State = "Doing"
	f, tr := orchFixture(t, "agent: {max_concurrent_agents: 5, max_concurrent_agents_by_state: {doing: 1}}", []tracker.Issue{orchIssue("a")})
	runner, started := orchBlocking(nil)
	f.loop.Runner = runner
	orchTick(t, f)
	if tr.idReads != 0 {
		t.Errorf("reconciliation without running issues made %d refresh reads", tr.idReads)
	}
	orchReceive(t, started)
	orchSetIssue(f, "a", func(i *tracker.Issue) { i.State = " DOING " })
	f.tr.mu.Lock()
	f.tr.issues["b"] = doing
	f.tr.mu.Unlock()
	orchTick(t, f)
	if !slices.Equal(tr.claims, []string{"a"}) {
		t.Fatalf("claims = %v: a now holds the only doing slot, so b must wait", tr.claims)
	}
	if tr.idReads != 1 {
		t.Errorf("refresh reads = %d, want one batched read", tr.idReads)
	}
	orchSetIssue(f, "a", func(i *tracker.Issue) { i.State = "Todo" })
	orchTick(t, f)
	if !slices.Equal(tr.claims, []string{"a", "b"}) {
		t.Fatalf("claims = %v: a left doing, so b must start", tr.claims)
	}
	if f.loop.active["a"].session.attempt > 1 {
		t.Error("an active refresh restarted the worker")
	}
}

// §8.5: an active issue that loses a required label is no longer routable. Its
// worker stops and its workspace stays.
func TestSpec17_4LostRequiredLabelStopsWithoutCleanup(t *testing.T) {
	t.Parallel()
	issue := orchIssue("a")
	issue.Labels = []string{"ready"}
	f, _ := orchFixture(t, "tracker: {required_labels: [ready]}", []tracker.Issue{issue})
	runner, started := orchBlocking(nil)
	f.loop.Runner = runner
	orchTick(t, f)
	req := orchReceive(t, started)
	orchSetIssue(f, "a", func(i *tracker.Issue) { i.Labels = nil })
	orchTick(t, f)
	orchWait(t, f)
	if len(f.loop.sessions) != 0 || f.loop.retries.Len() != 0 {
		t.Errorf("unroutable issue still claimed: %d sessions, %d retries", len(f.loop.sessions), f.loop.retries.Len())
	}
	if _, err := os.Stat(req.Workspace); err != nil {
		t.Errorf("workspace of a nonterminal issue: %v", err)
	}
}

// §8.5: if the state refresh fails, workers keep running and the next tick
// tries again.
func TestSpec17_4RefreshFailureKeepsWorkers(t *testing.T) {
	t.Parallel()
	f, tr := orchFixture(t, "", []tracker.Issue{orchIssue("a")})
	runner, started := orchBlocking(nil)
	f.loop.Runner = runner
	orchTick(t, f)
	req := orchReceive(t, started)
	orchSetIssue(f, "a", func(i *tracker.Issue) { i.State = "Done" })
	tr.refreshErr = errors.New("tracker down")
	orchTick(t, f)
	w := f.loop.active["a"]
	if w == nil || w.stop != workerRunning {
		t.Fatal("a failed refresh stopped the worker")
	}
	if _, err := os.Stat(req.Workspace); err != nil {
		t.Fatalf("workspace after failed refresh: %v", err)
	}
	tr.refreshErr = nil
	orchTick(t, f)
	orchWait(t, f)
	if _, err := os.Stat(req.Workspace); !os.IsNotExist(err) {
		t.Errorf("terminal workspace not cleaned once the refresh recovered: %v", err)
	}
}

// §17.4: abnormal exits back off by 10s·2^(n-1) up to the configured
// agent.max_retry_backoff_ms; a normal exit continues after 1s as attempt 1.
func TestSpec17_4RetryDelays(t *testing.T) {
	t.Parallel()
	const s = time.Second
	for name, tc := range map[string]struct {
		fm    string
		steps []func(TurnRequest) TurnResult
		want  []time.Duration
	}{
		"default cap":    {"", nil, []time.Duration{10 * s, 20 * s, 40 * s, 80 * s, 160 * s, 300 * s, 300 * s}},
		"configured cap": {"agent: {max_retry_backoff_ms: 25000}", nil, []time.Duration{10 * s, 20 * s, 25 * s, 25 * s}},
		"cap below base": {"agent: {max_retry_backoff_ms: 3000}", nil, []time.Duration{3 * s, 3 * s}},
		"continuation resets to attempt 1": {
			"agent: {max_turns: 1}",
			[]func(TurnRequest) TurnResult{failTurn, failTurn, settle, failTurn},
			[]time.Duration{10 * s, 20 * s, 1 * s, 20 * s},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := orchFixture(t, tc.fm, []tracker.Issue{orchIssue("a")}, tc.steps...)
			f.loop.FailureDelay = nil
			f.loop.ContinuationDelay = NewLoop(nil, nil, nil, nil, nil, nil).ContinuationDelay
			for i, want := range tc.want {
				before := time.Now()
				orchTick(t, f)
				orchWait(t, f)
				after := time.Now()
				at := orchRetry(t, f, "a").At
				if at.Before(before.Add(want)) || at.After(after.Add(want)) {
					t.Fatalf("exit %d: retry due in %s, want %s", i+1, at.Sub(before), want)
				}
				orchMakeDue(f)
			}
		})
	}
}

func TestSpec17_4BackoffDoesNotOverflow(t *testing.T) {
	t.Parallel()
	previous := time.Duration(0)
	for attempt := 1; attempt <= 200; attempt++ {
		got := FailureBackoff(attempt, math.MaxInt64)
		if got < previous || got <= 0 {
			t.Fatalf("attempt %d: backoff %s after %s", attempt, got, previous)
		}
		previous = got
	}
	if got := FailureBackoff(math.MaxInt, time.Minute); got != time.Minute {
		t.Errorf("attempt MaxInt = %s, want the 1m cap", got)
	}
}

// §17.4: retry queue entries include attempt, due time, identifier, and error.
// The durable entry is the checkpoint around the queued retry.
func TestSpec17_4RetryEntryFields(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", maxRetryError)
	for name, tc := range map[string]struct {
		fm   string
		run  turnFunc
		kind RetryKind
		want string
	}{
		"turn error": {"", func(context.Context, TurnRequest) (TurnResult, error) {
			return TurnResult{}, errors.New("agent exploded")
		}, RetryFailure, "turn failed: agent exploded"},
		"turn failure": {"", func(context.Context, TurnRequest) (TurnResult, error) { return TurnResult{Exit: TurnFailure}, nil }, RetryFailure, "turn failed"},
		"stalled turn": {"", func(context.Context, TurnRequest) (TurnResult, error) { return TurnResult{Exit: TurnTimeout}, nil }, RetryFailure, "turn timed out"},
		"before_run":   {"hooks: {before_run: exit 3}", nil, RetryFailure, "before_run failed: "},
		"normal exit":  {"agent: {max_turns: 1}", func(context.Context, TurnRequest) (TurnResult, error) { return TurnResult{Exit: TurnSuccess}, nil }, RetryContinuation, ""},
		"long error is bounded": {
			"", func(context.Context, TurnRequest) (TurnResult, error) { return TurnResult{}, errors.New(long) }, RetryFailure, "turn failed: é",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issue := orchIssue("opaque")
			issue.Identifier = "PROJ-7"
			f, _ := orchFixture(t, tc.fm, []tracker.Issue{issue})
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			f.loop.Runner = tc.run
			orchTick(t, f)
			orchWait(t, f)
			queued := orchRetry(t, f, "opaque")
			if queued.Kind != tc.kind || !strings.HasPrefix(queued.Error, tc.want) || (tc.want == "") != (queued.Error == "") || len(queued.Error) > maxRetryError {
				t.Errorf("queued retry = %+v, want error %q", queued, tc.want)
			}
			saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("opaque"))
			if err != nil {
				t.Fatal(err)
			}
			if saved.Attempt != 1 || saved.Issue.Identifier != "PROJ-7" || saved.Retry == nil || !saved.Retry.At.Equal(queued.At) || saved.Retry.Error != queued.Error {
				t.Errorf("saved entry = attempt %d identifier %q retry %+v, want attempt 1 PROJ-7 %+v", saved.Attempt, saved.Issue.Identifier, saved.Retry, queued)
			}
		})
	}
}

// §17.4: stall detection kills the session and schedules a retry. Drivers
// detect the stall and end the turn with TurnTimeout.
func TestSpec17_4StalledSessionIsRetired(t *testing.T) {
	t.Parallel()
	stall := func(TurnRequest) TurnResult { return TurnResult{Exit: TurnTimeout, ThreadID: "stalled"} }
	f, _ := orchFixture(t, "", []tracker.Issue{orchIssue("a")}, stall, failTurn)
	runner := &closingRunner{fakeRunner: f.runner}
	f.loop.Runner = runner
	orchTick(t, f)
	orchWait(t, f)
	if r := orchRetry(t, f, "a"); r.Kind != RetryFailure {
		t.Fatalf("retry after a stall = %+v, want a failure retry", r)
	}
	orchMakeDue(f)
	orchTick(t, f)
	orchWait(t, f)
	reqs := f.runner.recorded()
	if len(reqs) != 2 || reqs[1].Attempt != 2 || reqs[1].Turn != 1 {
		t.Fatalf("turns after a stall = %+v, want a new attempt", reqs)
	}
	if closed := runner.closeLog(); len(closed) == 0 || closed[0] != "a" {
		t.Errorf("closed sessions = %v, want the stalled one closed", closed)
	}
}

// §17.4: slot exhaustion requeues retries with an explicit error reason, and
// the wait does not consume an attempt.
func TestSpec17_4SlotExhaustionRequeuesRetry(t *testing.T) {
	t.Parallel()
	for name, fm := range map[string]string{
		"global":    "agent: {max_concurrent_agents: 1}",
		"per state": "agent: {max_concurrent_agents: 5, max_concurrent_agents_by_state: {todo: 1}}",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, tr := orchFixture(t, fm, []tracker.Issue{orchIssue("a")})
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			release := make(chan TurnResult, 1)
			runner, started := orchBlocking(release)
			f.loop.Runner = runner
			release <- TurnResult{Exit: TurnFailure}
			orchTick(t, f)
			orchReceive(t, started)
			orchWait(t, f)

			// Another issue takes the only slot while a backs off.
			f.tr.mu.Lock()
			f.tr.issues["b"] = orchIssue("b")
			f.tr.mu.Unlock()
			orchTick(t, f)
			if req := orchReceive(t, started); req.Issue.ID != "b" {
				t.Fatalf("started %s, want b", req.Issue.ID)
			}
			orchMakeDue(f)
			before := time.Now()
			orchTick(t, f)
			r := orchRetry(t, f, "a")
			if r.Error != "no available orchestrator slots" || r.Kind != RetryFailure || !r.At.After(before) {
				t.Fatalf("requeued retry = %+v", r)
			}
			saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("a"))
			if err != nil || saved.Retry == nil || saved.Retry.Error != r.Error {
				t.Fatalf("saved retry = %+v, %v", saved.Retry, err)
			}
			if !slices.Equal(tr.claims, []string{"a", "b"}) {
				t.Fatalf("claims = %v: a waiting retry keeps its claim", tr.claims)
			}

			orchSetIssue(f, "b", func(i *tracker.Issue) { i.State = "Done" })
			orchTick(t, f)
			orchWait(t, f)
			orchMakeDue(f)
			orchTick(t, f)
			if req := orchReceive(t, started); req.Issue.ID != "a" || req.Attempt != 2 {
				t.Fatalf("after the slot freed: %s attempt %d, want a attempt 2", req.Issue.ID, req.Attempt)
			}
		})
	}
}

// A failover replays inside its attempt, so the backoff of a later real
// failure counts only failures.
func TestFailoverDoesNotAdvanceAttemptOrBackoff(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(time.Hour)
	f, defers := chainFixture(t, []string{"agy", "claude", "pi"}, limited(later), limited(later), failTurn, failTurn)
	var ordinals []int
	f.loop.FailureDelay = func(attempt int) time.Duration {
		ordinals = append(ordinals, attempt)
		return 0
	}
	reqs := ticks(t, f, 4)
	if got := harnesses(reqs); got != "agy claude pi pi" {
		t.Fatalf("harnesses = %q, want the retry to skip the limited ones", got)
	}
	var attempts []int
	for _, req := range reqs {
		attempts = append(attempts, req.Attempt)
	}
	if !slices.Equal(attempts, []int{1, 1, 1, 2}) || !slices.Equal(ordinals, []int{1, 2}) {
		t.Errorf("attempts = %v, backoff ordinals = %v", attempts, ordinals)
	}
	if len(*defers) != 0 {
		t.Errorf("deferred: %+v", *defers)
	}
}

// Between the limit and the replay the issue can close or leave the active
// states. The next harness must not start on it.
func TestFailoverDoesNotReviveStoppedIssue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status      tracker.Status
		wantRemoved bool
	}{
		"terminal": {tracker.StatusClosed, true},
		"inactive": {"blocked", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var f *fixture
			f, defers := chainFixture(t, []string{"agy", "claude"}, func(req TurnRequest) TurnResult {
				f.tr.set("i-1", tc.status)
				return limited(time.Now().Add(time.Hour))(req)
			})
			reqs := ticks(t, f, 3)
			if got := harnesses(reqs); got != "agy" {
				t.Fatalf("harnesses = %q, want no replay", got)
			}
			if len(*defers) != 0 || len(f.loop.sessions) != 0 || f.loop.retries.Len() != 0 {
				t.Errorf("stopped issue still scheduled: defers %+v, %d sessions, %d retries", *defers, len(f.loop.sessions), f.loop.retries.Len())
			}
			if _, err := os.Stat(reqs[0].Workspace); os.IsNotExist(err) != tc.wantRemoved {
				t.Errorf("workspace stat = %v, want removed = %v", err, tc.wantRemoved)
			}
		})
	}
}

// A runner that reports a limit while reconciliation cancels it must neither
// switch harness nor defer the closed issue.
func TestReconcileCancellationWinsOverFailover(t *testing.T) {
	t.Parallel()
	f, _ := chainFixture(t, []string{"agy", "claude"})
	tr := &orchTracker{nativeStateTracker: nativeStateTracker{f.tr}}
	f.loop.Tracker = orchLambeReads{tr}
	started := make(chan TurnRequest, 4)
	f.loop.Runner = turnFunc(func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		started <- req
		<-ctx.Done()
		return limited(time.Now().Add(time.Hour))(req), nil
	})
	orchTick(t, f)
	req := orchReceive(t, started)
	f.tr.set("i-1", tracker.StatusClosed)
	orchTick(t, f)
	orchWait(t, f)
	if len(f.loop.sessions) != 0 || f.loop.retries.Len() != 0 || tr.deferred != 0 {
		t.Errorf("closed issue still scheduled: %d sessions, %d retries, %d deferrals", len(f.loop.sessions), f.loop.retries.Len(), tr.deferred)
	}
	if _, err := os.Stat(req.Workspace); !os.IsNotExist(err) {
		t.Errorf("workspace of the closed issue: %v", err)
	}
	orchTick(t, f)
	if len(started) != 0 {
		t.Errorf("another harness started: %+v", <-started)
	}
}

// Shutdown can also end a turn with a reported limit. The saved run stays on
// its harness and attempt, so the restarted daemon replays the same turn.
func TestShutdownDuringLimitKeepsHarnessAndAttempt(t *testing.T) {
	t.Parallel()
	f, _ := chainFixture(t, []string{"agy", "claude"})
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.loop.Tracker = orchLambeReads{&orchTracker{nativeStateTracker: nativeStateTracker{f.tr}}}
	started := make(chan TurnRequest, 1)
	f.loop.Runner = turnFunc(func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		started <- req
		<-ctx.Done()
		return limited(time.Now().Add(time.Hour))(req), nil
	})
	orchTick(t, f)
	orchReceive(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.loop.Close(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	s := checkpointSession(saved)
	retry := resumePoint(saved, s)
	if s.failover.Active.Name != "agy" || len(s.failover.History) != 0 || s.attempt != 1 || s.turn != 0 || retry.Kind != RetryContinuation {
		t.Errorf("resumed on %s attempt %d turn %d as kind %d (history %+v), want agy attempt 1 replaying turn 1",
			s.failover.Active.Name, s.attempt, s.turn, retry.Kind, s.failover.History)
	}
}

// orchLambeReads serves the regular profile's status reads.
type orchLambeReads struct{ *orchTracker }

func (o orchLambeReads) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	return o.fakeTracker.Dispatchable(ctx, q)
}
