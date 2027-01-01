package symphony

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// stageRunner is an AgentRunner that answers by stage id. A stage without an
// answer settles with "<id> output". It is safe for concurrent stages.
type stageRunner struct {
	mu        sync.Mutex
	calls     []TurnRequest
	closed    []string
	discarded []string
	active    int
	peak      int
	answers   map[string]func(ctx context.Context, req TurnRequest) (TurnResult, error)
}

func (r *stageRunner) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	r.active++
	r.peak = max(r.peak, r.active)
	answer := r.answers[req.Stage]
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	}()
	if answer != nil {
		return answer(ctx, req)
	}
	return settledStage(req), nil
}

func (r *stageRunner) CloseSession(_ context.Context, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, id)
}

func (r *stageRunner) DiscardSession(_ context.Context, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.discarded = append(r.discarded, id)
}

func (r *stageRunner) discardedIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.discarded)
}

func settledStage(req TurnRequest) TurnResult {
	return TurnResult{Exit: TurnSuccess, Settled: true, Output: req.Stage + " output", ThreadID: "th-" + req.Stage, ThreadHarness: "h"}
}

func (r *stageRunner) recorded() []TurnRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// highest is the largest number of turns seen running at once.
func (r *stageRunner) highest() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peak
}

// order lists the stages prompted so far.
func (r *stageRunner) order() string {
	var ids []string
	for _, call := range r.recorded() {
		ids = append(ids, call.Stage)
	}
	return strings.Join(ids, " ")
}

// answerOnce gives one answer and settles afterwards.
func answerOnce(first TurnResult, err error) func(context.Context, TurnRequest) (TurnResult, error) {
	var once sync.Once
	return func(_ context.Context, req TurnRequest) (res TurnResult, rerr error) {
		res = settledStage(req)
		once.Do(func() { res, rerr = first, err })
		return res, rerr
	}
}

const gateSpec = `[{"Name":"g"}]`

func stageFixture(t *testing.T, stages ...Stage) (*fixture, *stageRunner) {
	t.Helper()
	f := newFixture(t, "Shared rules.")
	runner := &stageRunner{answers: map[string]func(context.Context, TurnRequest) (TurnResult, error){}}
	f.loop.Runner = runner
	f.loop.PrepareWorkflow = func(_ string, wf Workflow) (Workflow, error) {
		wf.Stages = stages
		return wf, nil
	}
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	return f, runner
}

func tick(t *testing.T, f *fixture, n int) {
	t.Helper()
	for range n {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func diamond(parallel bool) []Stage {
	return []Stage{
		{ID: "plan", Prompt: "Plan {{ issue.title }}."},
		{ID: "test", DependsOn: []string{"plan"}, Parallel: parallel, Prompt: "Test after: {{ upstream.plan.output }}"},
		{ID: "lint", DependsOn: []string{"plan"}, Parallel: parallel, Prompt: "Lint."},
		{
			ID: "ship", DependsOn: []string{"test", "lint"},
			Prompt: "Ship:{% for s in upstream %} {{ s.id }}={{ s.summary }}/{{ s.status }};{% endfor %} {{ stages.plan.output }}",
		},
	}
}

func TestStagesRunInTopologicalOrderAndPassOutputsDownstream(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, diamond(false)...)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	tick(t, f, 1)
	if got := runner.order(); got != "plan test lint ship" {
		t.Fatalf("order = %q", got)
	}
	calls := runner.recorded()
	for i, want := range []string{
		"Shared rules.\n\nPlan fix the build.",
		"Shared rules.\n\nTest after: plan output",
		"Shared rules.\n\nLint.",
		"Shared rules.\n\nShip: test=test output/completed; lint=lint output/completed; plan output",
	} {
		if calls[i].Prompt != want {
			t.Errorf("prompt %d = %q, want %q", i, calls[i].Prompt, want)
		}
		if calls[i].Workspace != f.workspaceDir("i-1") || calls[i].Attempt != 1 || calls[i].Issue.ID != "i-1" ||
			calls[i].SessionID != StageSessionID("i-1", calls[i].Stage) {
			t.Errorf("request %d = %+v", i, calls[i])
		}
	}
	if runner.peak != 1 {
		t.Errorf("%d stages overlapped without parallel", runner.peak)
	}
	// The run itself is judged once, on what the last stage said.
	if len(f.gate.calls) != 1 || f.gate.calls[0].Stage != "" || f.gate.calls[0].Output != "ship output" {
		t.Errorf("run gate calls = %+v", f.gate.calls)
	}
	if _, err := os.Stat(f.workspaceDir("i-1")); !os.IsNotExist(err) {
		t.Error("finished run left its workspace")
	}
}

func TestParallelStagesOverlapAndFanInWaitsForAll(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, diamond(true)...)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	var both sync.WaitGroup
	both.Add(2)
	meet := func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		both.Done()
		met := make(chan struct{})
		go func() { both.Wait(); close(met) }()
		select {
		case <-met:
			return settledStage(req), nil
		case <-ctx.Done():
			return TurnResult{Exit: TurnCanceled}, ctx.Err()
		case <-time.After(10 * time.Second):
			return TurnResult{}, errors.New("the other parallel stage never started")
		}
	}
	runner.answers["test"], runner.answers["lint"] = meet, meet
	tick(t, f, 1)
	calls := runner.recorded()
	if len(calls) != 4 || calls[0].Stage != "plan" || calls[3].Stage != "ship" || runner.peak != 2 {
		t.Fatalf("order %q with peak %d", runner.order(), runner.peak)
	}
	if want := "test=test output/completed; lint=lint output/completed;"; !strings.Contains(calls[3].Prompt, want) {
		t.Errorf("fan-in prompt = %q", calls[3].Prompt)
	}
}

type slots struct {
	mu         sync.Mutex
	free, held int
}

func (b *slots) TryAcquire() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == b.free {
		return false
	}
	b.held++
	return true
}

func (b *slots) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held--
}

func (b *slots) inUse() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

func TestParallelStagesStayWithinConcurrencyBounds(t *testing.T) {
	t.Parallel()
	wide := []Stage{{ID: "a", Parallel: true}, {ID: "b", Parallel: true}, {ID: "c", Parallel: true}, {ID: "alone"}, {ID: "d", Parallel: true}}
	for name, tc := range map[string]struct {
		limit  int
		budget *slots
		peak   int
	}{
		"workflow limit": {limit: 2, peak: 2},
		"no parallelism": {limit: 1, peak: 1},
		"shared budget":  {limit: 10, budget: &slots{free: 2}, peak: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, runner := stageFixture(t, wide...)
			// Hold every turn until the expected overlap has been seen, then a
			// little longer so that a stage beyond the bound would show.
			linger := func(_ context.Context, req TurnRequest) (TurnResult, error) {
				for deadline := time.Now().Add(10 * time.Second); runner.highest() < tc.peak && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				time.Sleep(20 * time.Millisecond)
				return settledStage(req), nil
			}
			for _, stage := range wide {
				runner.answers[stage.ID] = linger
			}
			prepare := f.loop.PrepareWorkflow
			f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
				wf.MaxConcurrentAgents = tc.limit
				return prepare(label, wf)
			}
			if tc.budget != nil {
				f.loop.Budget = tc.budget
			}
			tick(t, f, 1)
			if len(runner.recorded()) != len(wide) || runner.peak != tc.peak {
				t.Errorf("order %q peak %d, want peak %d", runner.order(), runner.peak, tc.peak)
			}
			if tc.budget != nil {
				// The worker returns its own slot just after it finishes.
				for deadline := time.Now().Add(5 * time.Second); tc.budget.inUse() != 0; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%d budget slots leaked", tc.budget.inUse())
					}
				}
			}
		})
	}
}

func TestStageHarnessAndGatesApplyPerStage(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t,
		Stage{ID: "plan", Harness: HarnessChoice{Name: "claude", Model: "opus"}},
		Stage{ID: "build", DependsOn: []string{"plan"}, GateSpec: []byte(gateSpec), GateCheckTimeout: time.Minute},
	)
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Run = &RunSettings{Harnesses: []HarnessChoice{{Name: "pi"}, {Name: "agy"}}, GateCheckTimeout: time.Hour, AttemptCap: 4}
		wf.GateSpec = []byte(`"run"`)
		return prepare(label, wf)
	}
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}}
	tick(t, f, 1)
	calls := runner.recorded()
	if len(calls) != 2 || calls[0].Harness != (HarnessChoice{Name: "claude", Model: "opus"}) || calls[1].Harness.Name != "pi" {
		t.Fatalf("harnesses: %+v", calls)
	}
	if len(f.gate.calls) != 2 {
		t.Fatalf("gate calls = %+v", f.gate.calls)
	}
	stage, run := f.gate.calls[0], f.gate.calls[1]
	if stage.Stage != "build" || string(stage.GateSpec) != gateSpec || stage.Output != "build output" || stage.CheckTimeout != time.Minute || stage.AttemptCap != 4 {
		t.Errorf("stage gate request = %+v", stage)
	}
	if run.Stage != "" || string(run.GateSpec) != `"run"` || run.CheckTimeout != time.Hour {
		t.Errorf("run gate request = %+v", run)
	}
}

func TestStageLimitFailsOverToTheRunsFallback(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a", Harness: HarnessChoice{Name: "claude"}})
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Run = &RunSettings{Harnesses: []HarnessChoice{{Name: "pi"}, {Name: "agy"}}}
		return prepare(label, wf)
	}
	runner.answers["a"] = answerOnce(TurnResult{Exit: TurnDeferred, WakeAt: time.Now().Add(time.Hour), Output: "quota"}, nil)
	tick(t, f, 1)
	if got := harnesses(runner.recorded()); got != "claude agy" {
		t.Errorf("harnesses = %q", got)
	}
	if calls := runner.recorded(); calls[1].Turn != 1 || calls[1].Attempt != 1 {
		t.Errorf("replay = %+v", calls[1])
	}
}

func TestFailedStageStopsDownstreamAndRetryKeepsCompletedWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer func(context.Context, TurnRequest) (TurnResult, error)
		gates  []GateOutcome
		reason string
		prompt string
	}{
		"turn failure": {
			answer: answerOnce(TurnResult{Exit: TurnFailure}, errors.New("agent crashed")),
			gates:  []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}},
			reason: `skipped ship; stage "build" failed: turn failed: agent crashed`,
		},
		"gate rejection": {
			gates:  []GateOutcome{{Verdict: GateRed, Output: "2 tests fail"}, {Verdict: GateGreen}, {Verdict: GateGreen}},
			reason: `skipped ship; stage "build" failed: gate rejected the stage`,
			prompt: "rejected by its gate. Gate output:\n2 tests fail",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, runner := stageFixture(t,
				Stage{ID: "plan"},
				Stage{ID: "build", DependsOn: []string{"plan"}, GateSpec: []byte(gateSpec)},
				Stage{ID: "docs", DependsOn: []string{"plan"}},
				Stage{ID: "ship", DependsOn: []string{"build", "docs"}},
			)
			runner.answers["build"] = tc.answer
			f.gate.outcomes = tc.gates
			var rejected []string
			f.loop.OnGateRed = func(_ string, _ int, output string) { rejected = append(rejected, output) }
			// Hold the retry, so the failed run can be inspected.
			f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
			tick(t, f, 1)
			if got := runner.order(); got != "plan build" {
				t.Fatalf("stages after the failure ran: %q", got)
			}
			saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
			if err != nil {
				t.Fatal(err)
			}
			if saved.Phase != checkpointRetry || saved.Retry == nil || saved.Retry.Kind != RetryFailure || saved.Retry.Error != tc.reason {
				t.Errorf("phase %s retry %+v, want %q", saved.Phase, saved.Retry, tc.reason)
			}
			for id, want := range map[string]stageState{"plan": stageCompleted, "build": stageFailed, "docs": stagePending, "ship": stageSkipped} {
				if got := saved.Stages[id].State; got != want {
					t.Errorf("stage %s = %q, want %q", id, got, want)
				}
			}
			if issue, _ := f.tr.get("i-1"); issue.Assignee == "" {
				t.Error("failed run gave up its claim")
			}

			f.loop.retries.Add(Retry{IssueID: "i-1", Kind: RetryFailure, At: time.Now()})
			tick(t, f, 1)
			if got := runner.order(); got != "plan build build docs ship" {
				t.Fatalf("retry order = %q", got)
			}
			retry := runner.recorded()[2]
			if retry.Attempt != 2 || retry.Turn != 1 || !strings.Contains(retry.Prompt, tc.prompt) {
				t.Errorf("retry = attempt %d turn %d %q", retry.Attempt, retry.Turn, retry.Prompt)
			}
			if tc.prompt != "" && (len(rejected) != 1 || rejected[0] != `stage "build": 2 tests fail`) {
				t.Errorf("reported rejections = %q", rejected)
			}
		})
	}
}

// A stage already running beside the failed one finishes, and is not repeated.
func TestParallelSiblingOfAFailedStageIsKept(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "bad", Parallel: true}, Stage{ID: "good", Parallel: true}, Stage{ID: "end", DependsOn: []string{"good", "bad"}})
	goodStarted, badFailed := make(chan struct{}), make(chan struct{})
	first := true
	runner.answers["bad"] = func(_ context.Context, req TurnRequest) (TurnResult, error) {
		if !first {
			return settledStage(req), nil
		}
		first = false
		<-goodStarted
		close(badFailed)
		return TurnResult{Exit: TurnFailure}, nil
	}
	runner.answers["good"] = func(_ context.Context, req TurnRequest) (TurnResult, error) {
		close(goodStarted)
		<-badFailed
		return settledStage(req), nil
	}
	tick(t, f, 2)
	ids := strings.Fields(runner.order())
	if len(ids) != 4 || ids[2] != "bad" || ids[3] != "end" {
		t.Errorf("order = %v", ids)
	}
}

func TestRunGateRejectionRepeatsEveryStage(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a"}, Stage{ID: "b", DependsOn: []string{"a"}})
	f.gate.outcomes = []GateOutcome{{Verdict: GateRed, Output: "still broken"}, {Verdict: GateGreen}}
	tick(t, f, 2)
	if got := runner.order(); got != "a b a b" {
		t.Fatalf("order = %q", got)
	}
	for _, call := range runner.recorded()[2:] {
		if call.Attempt != 2 || call.ThreadID != "th-"+call.Stage || !strings.Contains(call.Prompt, "still broken") {
			t.Errorf("repeat of %s = %+v", call.Stage, call)
		}
	}
}

func TestStageGateErrorRetriesTheGateOnlyThenEscalates(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a", GateSpec: []byte(gateSpec)}, Stage{ID: "b", DependsOn: []string{"a"}})
	f.gate.outcomes = []GateOutcome{{Verdict: GateErr}, {Verdict: GateErr}, {Verdict: GateGreen}, {Verdict: GateGreen}}
	tick(t, f, 1)
	if got := runner.order(); got != "a b" || len(f.gate.calls) != 4 {
		t.Errorf("order %q after %d gate calls", got, len(f.gate.calls))
	}

	f, runner = stageFixture(t, Stage{ID: "a", GateSpec: []byte(gateSpec)}, Stage{ID: "b", DependsOn: []string{"a"}})
	f.gate.outcomes = slices.Repeat([]GateOutcome{{Verdict: GateErr, Output: "no gh"}}, gateEscalationThreshold)
	tick(t, f, 1)
	if got := runner.order(); got != "a" || len(f.gate.calls) != gateEscalationThreshold {
		t.Errorf("order %q after %d gate calls", got, len(f.gate.calls))
	}
	if _, err := os.Stat(f.loop.checkpointPath("i-1")); !os.IsNotExist(err) {
		t.Error("escalated run kept its checkpoint")
	}
	for i, call := range f.gate.calls {
		if want := i == gateEscalationThreshold-1; call.LastTry != want {
			t.Errorf("gate call %d: LastTry = %v, want %v", i+1, call.LastTry, want)
		}
	}
}

func TestUnresolvedStageGatesNeverPass(t *testing.T) {
	t.Parallel()
	f, _ := stageFixture(t, Stage{ID: "a", Gates: map[string]any{"dir": "x"}})
	tick(t, f, 1)
	if len(f.gate.calls) != 0 {
		t.Error("the run was judged although a stage's gates never ran")
	}
}

func TestDeferredStageResumesWhereItStopped(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a"}, Stage{ID: "b", DependsOn: []string{"a"}})
	var defers []deferCall
	f.loop.Tracker = &deferTracker{Tracker: f.tr, calls: &defers}
	wake := time.Now().Add(50 * time.Millisecond)
	runner.answers["b"] = answerOnce(TurnResult{Exit: TurnDeferred, WakeAt: wake, Output: "quota"}, nil)
	tick(t, f, 1)
	if len(defers) != 1 || !strings.Contains(defers[0].reason, `stage "b": quota`) {
		t.Fatalf("defers = %+v", defers)
	}
	time.Sleep(time.Until(wake))
	if err := f.tr.Release(t.Context(), "i-1"); err != nil {
		t.Fatal(err)
	}
	f.tr.set("i-1", tracker.StatusReady)
	tick(t, f, 1)
	calls := runner.recorded()
	if got := runner.order(); got != "a b b" || calls[2].Attempt != 1 || calls[2].Turn != 1 {
		t.Errorf("order %q, last %+v", got, calls[len(calls)-1])
	}
}

func TestStageTurnLimitAndContinuation(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a"}, Stage{ID: "b", DependsOn: []string{"a"}})
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.MaxTurns = 2
		return prepare(label, wf)
	}
	f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
	runner.answers["a"] = answerOnce(TurnResult{Exit: TurnSuccess, ThreadID: "live"}, nil)
	runner.answers["b"] = func(context.Context, TurnRequest) (TurnResult, error) { return TurnResult{Exit: TurnSuccess}, nil }
	tick(t, f, 1)
	calls := runner.recorded()
	if got := runner.order(); got != "a a b b" {
		t.Fatalf("order = %q", got)
	}
	if calls[1].Turn != 2 || calls[1].ThreadID != "live" || !strings.Contains(calls[1].Prompt, "Continue or hand off") {
		t.Errorf("second turn = %+v", calls[1])
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil || saved.Retry == nil || saved.Retry.Error != `stage "b" failed: turn limit reached` {
		t.Errorf("retry = %+v, %v", saved.Retry, err)
	}
}

// Shutdown cancels running stages. A new daemon stops any agent they left
// behind, keeps completed stages, and replays the rest in the same attempt.
func TestRestartResumesStageGraph(t *testing.T) {
	t.Parallel()
	stages := []Stage{{ID: "a"}, {ID: "b", DependsOn: []string{"a"}, Parallel: true}, {ID: "c", DependsOn: []string{"a"}, Parallel: true}, {ID: "d", DependsOn: []string{"b", "c"}}}
	f, runner := stageFixture(t, stages...)
	started := make(chan int, 2)
	orphan := func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		// An agent that outlives its supervisor.
		cmd := exec.Command("sleep", "300")
		proc.PrepareGroup(cmd)
		if err := cmd.Start(); err != nil {
			return TurnResult{}, err
		}
		go func() { _ = cmd.Wait() }()
		if err := req.RecordAgent(cmd.Process.Pid); err != nil {
			return TurnResult{}, err
		}
		started <- cmd.Process.Pid
		<-ctx.Done()
		return TurnResult{Exit: TurnCanceled}, ctx.Err()
	}
	runner.answers["b"], runner.answers["c"] = orphan, orphan
	if err := f.loop.Loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	pids := []int{<-started, <-started}
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = proc.Kill(pid, syscall.SIGKILL)
		}
	})
	if err := f.loop.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	next := &stageRunner{}
	loop := NewLoop(f.tr, f.loader, next, f.gate, f.spaces, f.loop.Log)
	loop.CheckpointDir, loop.ContinuationDelay = f.loop.CheckpointDir, 0
	restarted := &waitingLoop{loop}
	if err := restarted.Restore(t.Context(), "lambe"); err != nil {
		t.Fatal(err)
	}
	for _, pid := range pids {
		if err := proc.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("stage agent %d survived recovery: %v", pid, err)
		}
	}
	if err := restarted.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	ids := strings.Fields(next.order())
	if len(ids) == 3 {
		slices.Sort(ids[:2])
	}
	if !slices.Equal(ids, []string{"b", "c", "d"}) {
		t.Fatalf("resumed stages = %v", ids)
	}
	for _, call := range next.recorded() {
		if call.Attempt != 1 || call.Turn != 1 {
			t.Errorf("%s resumed at attempt %d turn %d", call.Stage, call.Attempt, call.Turn)
		}
	}
	if prompt := next.recorded()[0].Prompt; !strings.Contains(prompt, "Shared rules.") {
		t.Errorf("prompt = %q", prompt)
	}
}

func TestStageHooksRunOncePerAttemptAndSessionsAreClosed(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "a"}, Stage{ID: "b", DependsOn: []string{"a"}})
	log := filepath.Join(f.dir, "hooks")
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Hooks = map[HookName]string{
			HookBeforeRun: fmt.Sprintf("echo before >> %q", log), HookAfterRun: fmt.Sprintf("echo after >> %q", log),
		}
		return prepare(label, wf)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	f.loop.Observe = func(p Progress) {
		mu.Lock()
		defer mu.Unlock()
		seen[p.Stage] = true
	}
	tick(t, f, 1)
	got, err := os.ReadFile(log) // #nosec G304 -- test fixture
	if err != nil || string(got) != "before\nafter\n" {
		t.Errorf("hooks ran as %q, %v", got, err)
	}
	for _, id := range []string{"a", "b"} {
		if !slices.Contains(runner.closed, StageSessionID("i-1", id)) || !seen[id] {
			t.Errorf("stage %s: closed sessions %v, reported %v", id, runner.closed, seen)
		}
	}
}

// Without stages every request is the one a single-stage run always made, and
// its checkpoint gains no field.
func TestSingleStageRunIsUnchangedByStages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }} on attempt {{ attempt }}", failTurn, settle)
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	tick(t, f, 1)
	raw, err := os.ReadFile(f.loop.checkpointPath("i-1"))
	if err != nil || strings.Contains(strings.ToLower(string(raw)), `"stage`) {
		t.Errorf("checkpoint mentions stages: %s, %v", raw, err)
	}
	tick(t, f, 1)
	calls := f.runner.recorded()
	if len(calls) != 2 || calls[1].SessionID != "i-1" || calls[1].Stage != "" || calls[1].RecordAgent != nil || calls[1].Prompt != "work fix the build on attempt 2" {
		t.Errorf("calls = %+v", calls)
	}
	if len(f.gate.calls) != 1 || f.gate.calls[0].Stage != "" {
		t.Errorf("gate calls = %+v", f.gate.calls)
	}
}

// The Symphony profile is defined by the spec, which has no stages.
func TestSymphonyProfileIgnoresStages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "x", settle)
	f.loop.SymphonyProfile = true
	f.loop.PrepareWorkflow = nil
	if err := os.WriteFile(f.wfPath, []byte("---\nstages: [{id: a}]\ntracker: {active_states: [ready, in_progress], terminal_states: [closed]}\n---\nBody only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loader.Reload(); err != nil {
		t.Fatal(err)
	}
	issue, _ := f.tr.get("i-1")
	issue.Identifier, issue.State, issue.Dispatchable = "I-1", "ready", true
	f.tr.issues["i-1"] = issue
	tick(t, f, 1)
	calls := f.runner.recorded()
	if len(calls) == 0 || calls[0].Stage != "" || calls[0].Prompt != "Body only" {
		t.Errorf("calls = %+v", calls)
	}
}

// slowChecker lengthens a failover, which asks for the next harness while it
// changes the stage's failover state.
type slowChecker struct{ *stageRunner }

func (slowChecker) HarnessAvailable(HarnessChoice) error {
	time.Sleep(5 * time.Millisecond)
	return nil
}

// A stage that trips one limit after another must not share its failover state
// with the checkpoint a parallel sibling is writing: that is a concurrent map
// read and write, which kills the process.
func TestParallelStageFailoverDoesNotRaceWithCheckpoints(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "limited", Parallel: true}, Stage{ID: "busy", Parallel: true})
	prepare := f.loop.PrepareWorkflow
	f.loop.Runner = slowChecker{runner}
	const last = "h15"
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Run = &RunSettings{}
		for i := range 16 {
			wf.Run.Harnesses = append(wf.Run.Harnesses, HarnessChoice{Name: fmt.Sprintf("h%d", i)})
		}
		return prepare(label, wf)
	}
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	limits := make(chan struct{}, 16)
	runner.answers["limited"] = func(_ context.Context, req TurnRequest) (TurnResult, error) {
		if req.Harness.Name == last {
			close(limits)
			return settledStage(req), nil
		}
		limits <- struct{}{} // the sibling saves while this limit is handled
		return TurnResult{Exit: TurnDeferred, WakeAt: time.Now().Add(time.Hour), Output: "quota"}, nil
	}
	runner.answers["busy"] = func(_ context.Context, req TurnRequest) (TurnResult, error) {
		for range limits {
			if err := req.RecordThread("th", "h"); err != nil {
				return TurnResult{}, err
			}
		}
		return settledStage(req), nil
	}
	tick(t, f, 1)
	if calls := runner.recorded(); len(calls) != 17 {
		t.Errorf("%d turns, want 16 harnesses tried and one busy sibling", len(calls))
	}
}

func TestResumeStages(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run         stageRun
		nextAttempt bool
		state       stageState
		turn        int
	}{
		"completed is kept":                 {run: stageRun{State: stageCompleted, Turn: 3}, state: stageCompleted, turn: 3},
		"completed survives a new attempt":  {run: stageRun{State: stageCompleted, Turn: 3}, nextAttempt: true, state: stageCompleted, turn: 3},
		"settled output waits for its gate": {run: stageRun{State: stageGating, Turn: 2}, state: stageGating, turn: 2},
		"interrupted turn is replayed":      {run: stageRun{State: stageRunning, Turn: 3}, state: stagePending, turn: 2},
		"failed starts over":                {run: stageRun{State: stageFailed, Turn: 3}, state: stagePending},
		"skipped starts over":               {run: stageRun{State: stageSkipped}, state: stagePending},
		"new attempt starts over":           {run: stageRun{State: stageRunning, Turn: 3}, nextAttempt: true, state: stagePending},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			once := resumeStages(map[string]stageRun{"a": tc.run}, tc.nextAttempt)
			// A second interruption before the stage runs again changes nothing.
			for pass, got := range []stageRun{once["a"], resumeStages(once, false)["a"]} {
				if got.State != tc.state || got.Turn != tc.turn {
					t.Errorf("pass %d: %q at turn %d, want %q at turn %d", pass+1, got.State, got.Turn, tc.state, tc.turn)
				}
			}
		})
	}
}

// whenGate answers when commands from a table and judges like the gate it wraps.
type whenGate struct {
	GateEvaluator
	answer func(command string, attempt int) (bool, error)
}

func (g whenGate) CheckStage(_ context.Context, req GateRequest, command string) (bool, error) {
	return g.answer(command, req.Attempt)
}

// A skipped stage is completed without an agent, and a rejected attempt asks
// again, so the work can move from one stage to its alternative.
func TestWhenChoosesTheStageOnEveryAttempt(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t,
		Stage{ID: "easy", When: "easy", GateSpec: []byte(gateSpec)},
		Stage{ID: "hard", DependsOn: []string{"easy"}, When: "hard"},
		Stage{ID: "review", DependsOn: []string{"hard"}, Prompt: "[{{ upstream.hard.output }}]"},
	)
	f.gate.outcomes = []GateOutcome{{Verdict: GateRed, Output: "nothing written"}, {Verdict: GateRed, Output: "rejected"}, {Verdict: GateGreen}}
	f.loop.Gates = whenGate{f.loop.Gates, func(command string, attempt int) (bool, error) {
		return (command == "hard") == (attempt > 1), nil
	}}
	tick(t, f, 3)
	if got := runner.order(); got != "easy hard review hard review" {
		t.Fatalf("order = %q", got)
	}
	if got := runner.recorded()[1].Prompt; !strings.Contains(got, "nothing written") {
		t.Errorf("the stage that took over was not told why: %q", got)
	}
	if got := runner.recorded()[2].Prompt; !strings.Contains(got, "[hard output]") {
		t.Errorf("review prompt = %q", got)
	}
}

// A stage that started is finished, even when its own work changes the answer.
func TestWhenIsNotAskedAgainForAStartedStage(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t,
		Stage{ID: "a", When: "a", GateSpec: []byte(gateSpec)},
		Stage{ID: "b", DependsOn: []string{"a"}},
	)
	f.loop.Tracker = &deferTracker{Tracker: f.tr, calls: new([]deferCall)}
	wake := time.Now().Add(50 * time.Millisecond)
	runner.answers["a"] = answerOnce(TurnResult{Exit: TurnDeferred, WakeAt: wake, Output: "quota"}, nil)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}}
	asked := 0
	f.loop.Gates = whenGate{f.loop.Gates, func(string, int) (bool, error) {
		asked++
		return asked == 1, nil
	}}
	tick(t, f, 1)
	time.Sleep(time.Until(wake))
	if err := f.tr.Release(t.Context(), "i-1"); err != nil {
		t.Fatal(err)
	}
	f.tr.set("i-1", tracker.StatusReady)
	tick(t, f, 1)
	if got := runner.order(); got != "a a b" || asked != 1 {
		t.Fatalf("order = %q after asking %d times", got, asked)
	}
	if len(f.gate.calls) != 2 || f.gate.calls[0].Stage != "a" {
		t.Errorf("gate calls = %+v", f.gate.calls)
	}
}

// The reason reaches the stage that takes over even across a skipped one.
func TestHandoffReasonCrossesASkippedStage(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t,
		Stage{ID: "cheap", When: "cheap", GateSpec: []byte(gateSpec)},
		Stage{ID: "mid", DependsOn: []string{"cheap"}, When: "mid"},
		Stage{ID: "hard", DependsOn: []string{"mid"}, When: "hard"},
	)
	f.gate.outcomes = []GateOutcome{{Verdict: GateRed, Output: "no tests"}, {Verdict: GateGreen}}
	f.loop.Gates = whenGate{f.loop.Gates, func(command string, attempt int) (bool, error) {
		return command == map[int]string{1: "cheap", 2: "hard"}[attempt], nil
	}}
	tick(t, f, 2)
	calls := runner.recorded()
	if got := runner.order(); got != "cheap hard" || !strings.Contains(calls[1].Prompt, "no tests") {
		t.Errorf("order = %q, last prompt = %q", got, calls[len(calls)-1].Prompt)
	}
}

func TestSkippedLastStageLeavesTheOutputBeforeIt(t *testing.T) {
	t.Parallel()
	f, _ := stageFixture(t, Stage{ID: "easy"}, Stage{ID: "hard", DependsOn: []string{"easy"}, When: "hard"})
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	f.loop.Gates = whenGate{f.loop.Gates, func(string, int) (bool, error) { return false, nil }}
	tick(t, f, 1)
	if len(f.gate.calls) != 1 || f.gate.calls[0].Output != "easy output" {
		t.Errorf("gate calls = %+v", f.gate.calls)
	}
}
