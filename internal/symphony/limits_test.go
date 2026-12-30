package symphony

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// queueFixture is chainFixture with n ready issues and one worker at a time.
func queueFixture(t *testing.T, chain []string, n int, steps ...func(TurnRequest) TurnResult) (*fixture, *[]deferCall) {
	t.Helper()
	f, defers := chainFixture(t, chain, steps...)
	for i := 2; i <= n; i++ {
		id := fmt.Sprintf("i-%d", i)
		f.tr.issues[id] = tracker.Issue{ID: id, Identifier: id, Title: "more work", Status: tracker.StatusReady}
	}
	f.loop.Loader.Current().MaxConcurrentAgents = 1
	return f, defers
}

func unclaimed(f *fixture) int {
	f.tr.mu.Lock()
	defer f.tr.mu.Unlock()
	n := 0
	for _, issue := range f.tr.issues {
		if issue.Status == tracker.StatusReady && issue.Assignee == "" {
			n++
		}
	}
	return n
}

// probeNow makes every known limit due for a probe.
func probeNow(h *HarnessLimits) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, limit := range h.limits {
		limit.probeAt = time.Now()
	}
}

func TestOneLimitHoldsTheWholeQueue(t *testing.T) {
	t.Parallel()
	f, defers := queueFixture(t, []string{"claude"}, 5, limited(time.Now().Add(time.Hour)))
	if got := harnesses(ticks(t, f, 6)); got != "claude" {
		t.Fatalf("agents started = %q, want only the task that found the limit", got)
	}
	if len(*defers) != 1 || unclaimed(f) != 4 {
		t.Fatalf("defers = %d, unclaimed = %d; want the other tasks left in the queue", len(*defers), unclaimed(f))
	}
	a := f.loop.Activity()
	if wait := time.Until(a.NextAt); a.HoldsClaims || wait <= 0 || wait > firstLimitProbe {
		t.Errorf("activity = %+v, want a scan when the limit can be probed", a)
	}
}

// The configured harness is limited the same way when no chain is pinned.
func TestLimitHoldsWorkOnTheDefaultHarness(t *testing.T) {
	t.Parallel()
	f, _ := queueFixture(t, nil, 3)
	runner := newFakeRunner(limited(time.Now().Add(time.Hour)))
	f.loop.Runner = defaultHarnessFakeRunner{fakeRunner: runner, harness: HarnessChoice{Name: "claude"}}
	ticks(t, f, 4)
	if runner.count() != 1 || unclaimed(f) != 2 {
		t.Fatalf("agents started = %d, unclaimed = %d", runner.count(), unclaimed(f))
	}
}

func TestProbeReopensALimitedHarness(t *testing.T) {
	t.Parallel()
	f, _ := queueFixture(t, []string{"claude"}, 4, limited(time.Now().Add(time.Hour)), settle, settle, settle)
	ticks(t, f, 2)
	probeNow(f.loop.Limits)
	if got := len(ticks(t, f, 6)); got != 4 {
		t.Fatalf("turns = %d, want the successful probe to release the rest of the queue", got)
	}
}

func TestFailedProbeKeepsTheQueueHeld(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(time.Hour)
	f, defers := queueFixture(t, []string{"claude"}, 4, limited(later), limited(later))
	ticks(t, f, 2)
	probeNow(f.loop.Limits)
	if got := len(ticks(t, f, 4)); got != 2 || len(*defers) != 2 || unclaimed(f) != 2 {
		t.Fatalf("turns = %d, defers = %d, unclaimed = %d; want exactly one probe", got, len(*defers), unclaimed(f))
	}
}

// Later tasks go straight to the fallback, and a task leaves out fallbacks
// that another one found limited.
func TestTasksSkipHarnessesOthersFoundLimited(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(time.Hour)
	f, _ := queueFixture(t, []string{"agy", "claude", "pi"}, 3, limited(later), limited(later), settle, settle, settle)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}, {Verdict: GateGreen}}
	if got := harnesses(ticks(t, f, 8)); got != "agy claude pi pi pi" {
		t.Fatalf("harness order = %q, want each limit discovered once", got)
	}
}

func TestLoopsShareLimits(t *testing.T) {
	t.Parallel()
	first, _ := queueFixture(t, []string{"claude"}, 1, limited(time.Now().Add(time.Hour)))
	second, _ := queueFixture(t, []string{"claude"}, 1, settle)
	second.loop.Limits = first.loop.Limits
	ticks(t, first, 1)
	if got := ticks(t, second, 2); len(got) != 0 {
		t.Fatalf("second store started %q on a harness the first found limited", harnesses(got))
	}
}

// Another agent environment can carry another account.
func TestLimitsAreSeparatePerAccount(t *testing.T) {
	t.Parallel()
	now := time.Now()
	claude := HarnessChoice{Name: "claude"}
	env := func(vars ...string) *RunSettings { return &RunSettings{Env: vars} }
	base := newLimitKey(LocalHost, env("A=1", "B=2"), claude)
	h := &HarnessLimits{}
	h.report(base, now.Add(time.Hour), now)
	if h.until(newLimitKey(LocalHost, env("B=2", "A=1"), claude), now).IsZero() {
		t.Error("the order of variables separated two equal environments")
	}
	for name, key := range map[string]limitKey{
		"environment": newLimitKey(LocalHost, env("A=1", "B=3"), claude),
		"worker host": newLimitKey("gpu", env("A=1", "B=2"), claude),
		"model":       newLimitKey(LocalHost, env("A=1", "B=2"), HarnessChoice{Name: "claude", Model: "haiku"}),
	} {
		if !h.until(key, now).IsZero() {
			t.Errorf("limit spread to another %s", name)
		}
	}
}

func TestLostClaimReturnsTheProbe(t *testing.T) {
	t.Parallel()
	f, _ := queueFixture(t, []string{"claude"}, 1, settle)
	f.loop.Tracker = &refusingTracker{Tracker: f.tr, refuse: 1}
	now := time.Now()
	f.loop.Limits.report(newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"}), now.Add(time.Hour), now)
	probeNow(f.loop.Limits)
	if got := len(ticks(t, f, 1)); got != 0 {
		t.Fatalf("turns = %d without a claim", got)
	}
	if got := len(ticks(t, f, 1)); got != 1 {
		t.Fatalf("turns = %d, want the probe still available after a lost claim", got)
	}
}

func TestHarnessLimitsProbeSchedule(t *testing.T) {
	t.Parallel()
	start := time.Now()
	key := newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"})
	reset := start.Add(24 * time.Hour)
	h := &HarnessLimits{}
	if !h.report(key, reset, start) || h.report(key, start.Add(time.Minute), start) {
		t.Fatal("only the first report opens the breaker")
	}
	if got := h.until(key, start); !got.Equal(reset) {
		t.Fatalf("limit ends %s, want the later of two reports", got)
	}

	var waits []string
	now := start
	for range 6 {
		pass := h.use(key, now)
		if pass.allowed {
			t.Fatalf("harness open at %s without a probe being due", now.Sub(start))
		}
		waits = append(waits, pass.retryAt.Sub(now).String())
		now = pass.retryAt
		if pass = h.use(key, now); !pass.allowed || !pass.probe {
			t.Fatalf("no probe at %s: %+v", now.Sub(start), pass)
		}
		if h.use(key, now).allowed {
			t.Fatal("a second run got through beside the probe")
		}
		h.report(key, reset, now)
	}
	if got := strings.Join(waits, " "); got != "1m0s 2m0s 4m0s 8m0s 15m0s 15m0s" {
		t.Errorf("waits between probes = %s", got)
	}

	if h.succeeded(key, start) {
		t.Error("a turn from before the last report reopened the harness")
	}
	if !h.succeeded(key, now.Add(time.Second)) || !h.use(key, now).allowed {
		t.Error("a later success did not reopen the harness")
	}

	h.report(key, now.Add(10*time.Second), now)
	if pass := h.use(key, now); !pass.retryAt.Equal(now.Add(10 * time.Second)) {
		t.Errorf("retry at %s, want the reset when it precedes the probe", pass.retryAt.Sub(now))
	}
	if pass := h.use(key, now.Add(10*time.Second)); !pass.allowed || pass.probe {
		t.Errorf("after the reset: %+v, want the harness fully open", pass)
	}
}

// Stages use what other runs learned.
func TestStagesSkipLimitedHarness(t *testing.T) {
	t.Parallel()
	f, _ := chainFixture(t, []string{"claude", "pi"}, settle, settle)
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Stages = []Stage{{ID: "a", Prompt: "a", Parallel: true}, {ID: "b", Prompt: "b", Parallel: true}}
		return prepare(label, wf)
	}
	now := time.Now()
	f.loop.Limits.report(newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"}), now.Add(time.Hour), now)
	if got := harnesses(ticks(t, f, 1)); got != "pi pi" {
		t.Fatalf("stage harnesses = %q, want both on the open fallback", got)
	}
}
