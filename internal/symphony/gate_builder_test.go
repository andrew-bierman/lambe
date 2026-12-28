package symphony

import "testing"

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
