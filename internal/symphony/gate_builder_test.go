package symphony

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type defaultHarnessFakeRunner struct {
	*fakeRunner
	harness HarnessChoice
}

func (r defaultHarnessFakeRunner) DefaultHarness(tracker.Issue) HarnessChoice { return r.harness }

type defaultHarnessStageRunner struct {
	*stageRunner
	harness HarnessChoice
}

func (r defaultHarnessStageRunner) DefaultHarness(tracker.Issue) HarnessChoice { return r.harness }

func TestRunGateRequestCarriesActiveBuilder(t *testing.T) {
	t.Parallel()
	f, _ := chainFixture(t, []string{"claude", "codex"}, settle)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	reqs := ticks(t, f, 1)
	if len(f.gate.calls) != 1 {
		t.Fatalf("gate calls = %+v, want 1", f.gate.calls)
	}
	gateReq := f.gate.calls[0]
	if gateReq.Builder.Name != "claude" {
		t.Errorf("gate request builder = %+v, want active harness claude", gateReq.Builder)
	}
	if len(reqs) != 1 || reqs[0].Harness != gateReq.Builder {
		t.Errorf("turn harness = %+v, gate builder = %+v", reqs, gateReq.Builder)
	}
}

func TestStageGateRequestCarriesStageBuilder(t *testing.T) {
	t.Parallel()
	stageBuilder := HarnessChoice{Name: "claude", Model: "opus"}
	f, _ := stageFixture(t, Stage{ID: "build", Harness: stageBuilder, GateSpec: []byte(`"stage"`)})
	prepare := f.loop.PrepareWorkflow
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.Run = &RunSettings{Harnesses: []HarnessChoice{{Name: "pi"}}}
		wf.GateSpec = []byte(`"run"`)
		return prepare(label, wf)
	}
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}}
	tick(t, f, 1)
	if len(f.gate.calls) != 2 {
		t.Fatalf("gate calls = %+v, want stage and run", f.gate.calls)
	}
	stageGate, runGate := f.gate.calls[0], f.gate.calls[1]
	if stageGate.Stage != "build" || stageGate.Builder != stageBuilder {
		t.Errorf("stage gate = %+v, want builder %+v", stageGate, stageBuilder)
	}
	if runGate.Stage != "" || runGate.Builder.Name != "pi" {
		t.Errorf("run gate = %+v, want run active builder pi", runGate)
	}
}

func TestGateRequestUsesRunnerDefaultHarnessWhenChainEmpty(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "Work {{ issue }}.", settle)
	f.loop.Runner = defaultHarnessFakeRunner{fakeRunner: f.runner, harness: HarnessChoice{Name: "pi"}}
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	tick(t, f, 1)
	if len(f.gate.calls) != 1 {
		t.Fatalf("gate calls = %+v, want 1", f.gate.calls)
	}
	if got := f.gate.calls[0].Builder.Name; got != "pi" {
		t.Errorf("gate request builder = %q, want runner default pi", got)
	}
}

func TestStageGateRequestUsesRunnerDefaultHarnessWhenChainEmpty(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "build", GateSpec: []byte(`"stage"`)})
	f.loop.Runner = defaultHarnessStageRunner{stageRunner: runner, harness: HarnessChoice{Name: "pi"}}
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}}
	tick(t, f, 1)
	if len(f.gate.calls) != 2 {
		t.Fatalf("gate calls = %+v, want stage and run", f.gate.calls)
	}
	for i, call := range f.gate.calls {
		if call.Builder.Name != "pi" {
			t.Errorf("gate call %d builder = %q, want runner default pi", i, call.Builder.Name)
		}
	}
}
