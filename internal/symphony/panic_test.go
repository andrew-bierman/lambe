package symphony

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// panickingGate panics on its first calls and is green afterwards.
type panickingGate struct{ panics, calls int }

func (g *panickingGate) Evaluate(context.Context, GateRequest) (GateOutcome, error) {
	g.calls++
	if g.calls <= g.panics {
		panic("gate bug")
	}
	return GateOutcome{Verdict: GateGreen}, nil
}

// panickingCloser is a runner whose turn and session teardown both panic.
type panickingCloser struct{ turnFunc }

func (panickingCloser) CloseSession(context.Context, string) { panic("close bug") }

func TestPanickingWorkerFailsOnlyItsOwnTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work on attempt {{ attempt }}")
	f.tr = newFakeTracker(
		tracker.Issue{ID: "bad", Title: "bad", Status: "ready"},
		tracker.Issue{ID: "good", Title: "good", Status: "ready"},
	)
	f.loop.Tracker = f.tr
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}}
	budget := &countingBudget{max: 2}
	f.loop.Budget = budget
	attempts := make(chan int, 2)
	f.loop.Runner = turnFunc(func(_ context.Context, req TurnRequest) (TurnResult, error) {
		if req.Issue.ID == "bad" {
			attempts <- req.Attempt
			if req.Attempt == 1 {
				panic("turn bug")
			}
		}
		return settle(req), nil
	})

	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.loop.sessions["good"] != nil || f.loop.sessions["bad"] == nil {
		t.Fatalf("sessions = %v, want only the panicked task left", f.loop.sessions)
	}
	if used := budget.inUse(); used != 0 {
		t.Errorf("budget slots in use = %d, want 0", used)
	}
	if r := f.loop.retries.items; len(r) != 1 || r[0].Kind != RetryFailure || !strings.Contains(r[0].Error, "turn bug") {
		t.Fatalf("retries = %+v, want one failure retry naming the panic", r)
	}

	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if first, second := <-attempts, <-attempts; first != 1 || second != 2 {
		t.Errorf("attempts = %d, %d, want the panic to use up attempt 1", first, second)
	}
	if len(f.loop.sessions) != 0 {
		t.Errorf("sessions = %v, want the retry to finish the task", f.loop.sessions)
	}
}

func TestPanickingGateRetriesWithoutTheAgent(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work", func(req TurnRequest) TurnResult {
		res := settle(req)
		res.Output = "done"
		return res
	})
	gate := &panickingGate{panics: 2}
	f.loop.Gates = gate
	for round, delay := range []time.Duration{FailureRetryBase, 2 * FailureRetryBase} {
		start := time.Now()
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		r := f.loop.retries.items
		if len(r) != 1 || r[0].Kind != RetryGate || r[0].Error != "panic: gate bug" || r[0].At.Before(start.Add(delay)) {
			t.Fatalf("round %d: retries = %+v, want a gate retry after %s", round, r, delay)
		}
		r[0].At = time.Now()
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.runner.count() != 1 || gate.calls != 3 || len(f.loop.sessions) != 0 {
		t.Errorf("turns = %d, gate calls = %d, sessions = %v; want 1, 3 and none", f.runner.count(), gate.calls, f.loop.sessions)
	}
}

func TestPanicDuringTeardownStillReportsTheWorker(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work")
	f.loop.Budget = &countingBudget{max: 1}
	f.loop.Runner = panickingCloser{func(context.Context, TurnRequest) (TurnResult, error) { panic("turn bug") }}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r := f.loop.retries.items; len(r) != 1 || r[0].Error != "panic: turn bug" {
		t.Fatalf("retries = %+v, want one failure retry", r)
	}
	f.loop.Runner = f.runner // the fixture closes the remaining session
}
