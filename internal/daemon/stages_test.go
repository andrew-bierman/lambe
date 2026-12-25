package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestPlanResolvesStageHarnessAndGates(t *testing.T) {
	t.Parallel()
	plan, err := planOne(t, `---
stages:
  - {id: plan, harness: claude/opus}
  - {id: build, depends_on: [plan], harness: codex, gates: {check_timeout: 3m, checks: [{type: shell, command: make}]}}
---
x`, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var wf symphony.Workflow
	if err := plan.apply(&wf); err != nil {
		t.Fatal(err)
	}
	if len(wf.Stages) != 2 || wf.Stages[0].Harness != (symphony.HarnessChoice{Name: "claude", Model: "opus"}) || wf.Stages[0].GateSpec != nil {
		t.Fatalf("stages = %+v", wf.Stages)
	}
	var specs []gate.Spec
	build := wf.Stages[1]
	if err := json.Unmarshal(build.GateSpec, &specs); err != nil || len(specs) != 1 || specs[0].Config.Command != "make" || build.GateCheckTimeout != 3*time.Minute {
		t.Errorf("build gates = %s, timeout %s, %v", build.GateSpec, build.GateCheckTimeout, err)
	}
	var names []string
	for _, choice := range plan.Harnesses() {
		names = append(names, choice.Name)
	}
	if !slices.Equal(names, []string{"pi", "claude", "codex"}) {
		t.Errorf("harnesses = %v", names)
	}
}

func TestStageGateDirResolvesBesideTheWorkflow(t *testing.T) {
	t.Parallel()
	cfg := overrideConfig(t.TempDir())
	wf := &symphony.Workflow{Stages: []symphony.Stage{{ID: "a", Gates: map[string]any{"dir": "checks"}}}}
	if err := CheckStages(cfg, cfg.WorkflowPath, wf); !errors.Is(err, errGates) || !strings.Contains(err.Error(), `stage "a"`) {
		t.Errorf("missing gate directory: %v", err)
	}
	writeText(t, filepath.Join(filepath.Dir(cfg.WorkflowPath), "checks", "t.formula.toml"), "[gate]\ntype = \"shell\"\ncommand = \"true\"\n")
	stages, err := planStages(cfg, filepath.Dir(cfg.WorkflowPath), wf)
	if err != nil || len(stages[0].GateSpec) == 0 {
		t.Errorf("stages = %+v, %v", stages, err)
	}
	if wf.Stages[0].GateSpec != nil {
		t.Error("resolving gates modified the shared workflow")
	}
}

func TestPlanRejectsUnusableStages(t *testing.T) {
	t.Parallel()
	for stage, want := range map[string]string{
		"harness: nope":                         `stage "a": unknown harness "nope"`,
		"harness: codex/gpt":                    "cannot take a model",
		"gates: {check_timeout: 3m}":            "gates needs dir or checks",
		"gates: {checks: [{type: shell}]}":      "command is required",
		"gates: {checks: []}":                   "non-empty list of gates",
		"gates: {dir: x, checks: [{type: s}]}":  "unknown gate type",
		"gates: {command: make}":                `unknown key "gates.command"`,
		"gates: {dir: ./definitely-not-a-file}": "no completion gates",
	} {
		_, err := planOne(t, "---\nstages: [{id: a, "+stage+"}]\n---\nx", "", "", "")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", stage, err, want)
		}
	}
}

func TestCheckRunsRequiresStageHarnesses(t *testing.T) {
	t.Parallel()
	cfg := overrideConfig(t.TempDir())
	cfg.HarnessProfiles["here"] = config.HarnessProfile{Driver: "claude", Command: []string{"sh"}}
	cfg.HarnessProfiles["absent"] = config.HarnessProfile{Driver: "claude", Command: []string{"/nonexistent/agent"}}
	cfg.Harness = "here"
	writeText(t, cfg.WorkflowPath, "---\nstages: [{id: a}, {id: b, harness: absent}]\n---\nx")
	plans, err := PlanRuns(cfg, overrides.Layers{})
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckRuns(cfg, plans, nil); err == nil || !strings.Contains(err.Error(), `stage "b"`) {
		t.Errorf("missing stage harness: %v", err)
	}
}

// Stage agents get their own driver and backend session, while their process
// and activity still belong to the issue.
func TestRunnerKeepsStageSessionsApart(t *testing.T) {
	t.Parallel()
	r, built := newTestRunner(t, func(*fakeDriver, string) harness.Outcome { return harness.Outcome{Kind: harness.OutcomeSettled} })
	var mu sync.Mutex
	threads := map[string]string{}
	var wg sync.WaitGroup
	for _, stage := range []string{"lint", "test"} {
		wg.Go(func() {
			req := turnReq(symphony.StageSessionID("i-1", stage))
			req.Stage, req.Issue = stage, tracker.Issue{ID: "i-1"}
			req.RecordThread = func(thread, _ string) error {
				mu.Lock()
				defer mu.Unlock()
				threads[stage] = thread
				return nil
			}
			if _, err := r.RunTurn(context.Background(), req); err != nil {
				t.Errorf("%s: %v", stage, err)
			}
		})
	}
	wg.Wait()
	if *built != 2 || threads["lint"] == threads["test"] || threads["lint"] == "" {
		t.Errorf("%d drivers, threads %v", *built, threads)
	}
	for _, stage := range []string{"lint", "test"} {
		r.CloseSession(context.Background(), symphony.StageSessionID("i-1", stage))
	}

	var recorded []int
	var issue string
	r.persist = func(id string, _ int) error { issue = id; return nil }
	req := symphony.TurnRequest{SessionID: symphony.StageSessionID("i-1", "lint"), Stage: "lint", Issue: tracker.Issue{ID: "i-1"}}
	req.RecordAgent = func(pgid int) error { recorded = append(recorded, pgid); return nil }
	if err := recordAgent(req, r.persistFor(issueOf(req)))(77, ""); err != nil || issue != "i-1" || !slices.Equal(recorded, []int{77}) {
		t.Errorf("recorded %v on %q, %v", recorded, issue, err)
	}
	req.RecordAgent = func(int) error { return errors.New("disk full") }
	if err := recordAgent(req, nil)(77, ""); err == nil {
		t.Error("an agent that recovery could not find was allowed to start")
	}
}
