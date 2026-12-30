package symphony

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// brokenRunner cannot start agents of the harnesses in broken.
type brokenRunner struct {
	*fakeRunner
	broken map[string]bool
	starts []string // every harness asked to start, in order
}

func (r *brokenRunner) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	r.mu.Lock()
	r.starts = append(r.starts, req.Harness.Name)
	broken := r.broken[req.Harness.Name]
	r.mu.Unlock()
	if broken {
		return TurnResult{Exit: TurnFailure}, fmt.Errorf("%w: login expired", ErrHarnessStart)
	}
	if err := req.RecordThread("th", req.Harness.Name); err != nil {
		return TurnResult{Exit: TurnFailure}, err
	}
	return r.fakeRunner.RunTurn(ctx, req)
}

func (r *brokenRunner) started() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.starts, " ")
}

func (r *brokenRunner) repair(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.broken, name)
}

func outageFixture(t *testing.T, chain []string, n int, broken string, steps ...func(TurnRequest) TurnResult) (*fixture, *brokenRunner, *[]deferCall) {
	t.Helper()
	f, defers := queueFixture(t, chain, n, steps...)
	runner := &brokenRunner{fakeRunner: f.runner, broken: map[string]bool{broken: true}}
	f.loop.Runner = runner
	for range n {
		f.gate.outcomes = append(f.gate.outcomes, GateOutcome{Verdict: GateGreen})
	}
	return f, runner, defers
}

// One task finds the broken harness; it and the others use the fallback.
func TestStartFailureFailsOverWithinTheAttempt(t *testing.T) {
	t.Parallel()
	f, runner, _ := outageFixture(t, []string{"claude", "pi"}, 3, "claude", settle, settle, settle)
	reqs := ticks(t, f, 8)
	if got := runner.started(); got != "claude pi pi pi" {
		t.Fatalf("starts = %q, want the outage discovered once", got)
	}
	for _, req := range reqs {
		if req.Attempt != 1 || req.Turn != 1 {
			t.Errorf("attempt %d turn %d, want the full prompt inside attempt 1", req.Attempt, req.Turn)
		}
	}
}

// Without a fallback the queue is not claimed task by task, and the first
// agent that starts reopens it, before its turn is over.
func TestStartFailureHoldsTheQueueUntilAnAgentStarts(t *testing.T) {
	t.Parallel()
	f, runner, defers := outageFixture(t, []string{"claude"}, 4, "claude", settle, settle, settle, settle)
	f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
	ticks(t, f, 4)
	if got := runner.started(); got != "claude" || unclaimed(f) != 3 || len(*defers) != 0 {
		t.Fatalf("starts = %q, unclaimed = %d, defers = %d; want one failed attempt and a held queue", got, unclaimed(f), len(*defers))
	}
	if a := f.loop.Activity(); time.Until(a.AdvanceAt) > firstLimitProbe {
		t.Errorf("activity = %+v, want a wakeup for the probe", a)
	}
	runner.repair("claude")
	probeNow(f.loop.outages)
	ticks(t, f, 5)
	if got := runner.count(); got != 3 {
		t.Fatalf("turns = %d after the repair, want the held tasks to run", got)
	}
}

func TestDeferReasonNamesTheBrokenHarness(t *testing.T) {
	t.Parallel()
	f, _, defers := outageFixture(t, []string{"claude", "pi"}, 1, "claude", limited(time.Now().Add(time.Hour)))
	ticks(t, f, 3)
	if len(*defers) != 1 {
		t.Fatalf("defers = %+v, want one", *defers)
	}
	for _, want := range []string{"claude cannot start", "pi limited until"} {
		if !strings.Contains((*defers)[0].reason, want) {
			t.Errorf("defer reason %q does not mention %q", (*defers)[0].reason, want)
		}
	}
}

func TestStageFailsOverWhenItsAgentCannotStart(t *testing.T) {
	t.Parallel()
	f, runner, _ := outageFixture(t, []string{"claude", "pi"}, 1, "claude", settle, settle)
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Stages = []Stage{{ID: "a", Prompt: "a"}, {ID: "b", Prompt: "b", DependsOn: []string{"a"}}}
		return prepare(label, wf)
	}
	ticks(t, f, 2)
	if got := runner.started(); got != "claude pi pi" {
		t.Fatalf("starts = %q, want both stages on the fallback", got)
	}
}
