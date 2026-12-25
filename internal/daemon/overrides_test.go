package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func writeText(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func overrideConfig(repo string) *config.Config {
	cfg := &config.Config{
		Harness:         "pi",
		HarnessProfiles: map[string]config.HarnessProfile{"team-claude": {Driver: "claude", Command: []string{"claude"}}},
		Trackers:        []config.Tracker{{Name: "api", Type: "repo", Path: repo}},
		WorkflowPath:    filepath.Join(repo, "WORKFLOW.md"),
	}
	cfg.Supervisor.SilenceTimeout, cfg.Supervisor.TurnTimeout = 10*time.Minute, time.Hour
	return cfg
}

// Every source on disk, resolved together the way `lambe run` does it.
func TestPlanRunsLayersEverySource(t *testing.T) {
	t.Parallel()
	repo, home := t.TempDir(), t.TempDir()
	user, local := filepath.Join(home, "overrides.yaml"), filepath.Join(repo, overrides.LocalFileName)
	writeText(t, filepath.Join(repo, "WORKFLOW.md"), "---\nharness: codex\nmax_turns: 5\nhooks: {before_run: wf, after_run: wf}\nenv: {A: wf, B: wf, C: wf}\n---\nx")
	writeText(t, local, "harness: agy\nmax_turns: 6\nenv: {B: local, C: local}\n")
	writeText(t, user, `
global: {harness: claude, model: opus, env: {C: user}}
stores: {api: {fallback_harness: "agy -> pi", hooks: {after_run: ""}}}
roles: {review: {harness: team-claude, supervisor: {turn_timeout: 3h, attempt_cap: 2}, gates: {check_timeout: 9m, checks: [{name: t, type: shell, command: make}]}}}
`)
	cfg := overrideConfig(repo)
	cfg.Workflows = []config.NamedWorkflow{{Name: "review", Label: "l", Path: cfg.WorkflowPath}}
	set, err := overrides.Load(overrides.Options{UserPath: user, RepoDir: repo, Flags: []string{"max_turns=7"}})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := PlanRuns(cfg, set.Layers())
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(cfg.WorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := symphony.ParseWorkflow(content, nil)
	if err != nil {
		t.Fatal(err)
	}
	wf := *loaded
	if err := plans[0].apply(&wf); err != nil {
		t.Fatal(err)
	}
	if wf.MaxTurns != 7 || wf.Hooks[symphony.HookBeforeRun] != "wf" || wf.Hooks[symphony.HookAfterRun] != "" {
		t.Errorf("max_turns %d hooks %v", wf.MaxTurns, wf.Hooks)
	}
	if loaded.Hooks[symphony.HookAfterRun] != "wf" {
		t.Error("applying overrides modified the shared workflow")
	}
	want := &symphony.RunSettings{
		Harnesses:   []symphony.HarnessChoice{{Name: "team-claude"}, {Name: "agy"}, {Name: "pi"}},
		Env:         []string{"A=wf", "B=local", "C=user"},
		TurnTimeout: 3 * time.Hour, AttemptCap: 2, GateCheckTimeout: 9 * time.Minute,
	}
	if !reflect.DeepEqual(wf.Run, want) {
		t.Errorf("run = %+v\nwant  %+v", wf.Run, want)
	}
	var specs []gate.Spec
	if err := json.Unmarshal(wf.GateSpec, &specs); err != nil || len(specs) != 1 || specs[0].Config.Command != "make" {
		t.Errorf("gates = %s, %v", wf.GateSpec, err)
	}
}

func TestPlanRunsRejectsUnusableSettings(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	writeText(t, filepath.Join(repo, "WORKFLOW.md"), "x")
	for flag, want := range map[string]string{
		"harness=claud":                                   `unknown harness "claud"`,
		"fallback_harness=agy -> nope":                    `unknown harness "nope"`,
		`fallback_harness=[{harness: codex, model: gpt}]`: "cannot take a model",
		"supervisor.turn_timeout=5m":                      "must exceed silence_timeout",
		"gates.dir=" + repo:                               "no completion gates",
	} {
		flags, err := overrides.FromFlags([]string{flag}, repo, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PlanRuns(overrideConfig(repo), overrides.Layers{Flags: flags}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", flag, err, want)
		}
	}
}

func TestRunSettingsReachTheDriver(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "agent")
	writeText(t, bin, "#!/bin/sh\n")
	if err := os.Chmod(bin, 0o700); err != nil { // #nosec G302 -- test executable
		t.Fatal(err)
	}
	cfg := overrideConfig(t.TempDir())
	cfg.HarnessProfiles["fake"] = config.HarnessProfile{Driver: "claude", Command: []string{bin}}
	r := newHarnessRunner("pi", cfg)
	req := symphony.TurnRequest{
		SessionID: "a", Workspace: t.TempDir(), Harness: symphony.HarnessChoice{Name: "fake", Model: "opus"},
		Run: &symphony.RunSettings{SilenceTimeout: time.Second, TurnTimeout: time.Minute},
	}
	drv, err := r.newDriver(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close(context.Background()) })
	if _, ok := drv.(*clistream.Driver); !ok {
		t.Fatalf("driver = %T, want the chosen harness", drv)
	}
	name, one := r.harnessFor(req)
	if name != "fake" || one.Supervisor.SilenceTimeout != time.Second || one.Supervisor.TurnTimeout != time.Minute || cfg.Supervisor.TurnTimeout != time.Hour {
		t.Errorf("%s runs with %+v", name, one.Supervisor)
	}
	if got := modelArgs("claude", "opus"); !slices.Equal(got, []string{"--model", "opus"}) || modelArgs("pi", "") != nil {
		t.Errorf("model args = %q", got)
	}
	if err := r.HarnessAvailable(symphony.HarnessChoice{Name: "fake"}); err != nil {
		t.Errorf("installed harness reported unavailable: %v", err)
	}
	cfg.HarnessProfiles["gone"] = config.HarnessProfile{Driver: "claude", Command: []string{bin + "-missing"}}
	if err := r.HarnessAvailable(symphony.HarnessChoice{Name: "gone"}); err == nil {
		t.Error("a missing executable must make a fallback unavailable")
	}
}

// A classified limit from the driver moves the run along the chain through
// the real runner, loop, and daemon.
func TestDaemonHotReloadsOverridesAndFailsOver(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "config", "overrides.yaml")
	writeText(t, user, "global: {harness: agy, fallback_harness: [claude], max_turns: 3}")
	writeText(t, filepath.Join(dir, "WORKFLOW.md"), "Work {{ issue }}")
	set, err := overrides.Load(overrides.Options{UserPath: user})
	if err != nil {
		t.Fatal(err)
	}
	tr := newFakeTracker()
	tr.issues["first"] = tracker.Issue{ID: "first", Title: "first", Status: "ready"}
	cfg := &config.Config{Harness: "pi", Supervisor: config.Supervisor{TickSeconds: 1, HeartbeatInterval: time.Hour, SilenceTimeout: time.Minute, TurnTimeout: time.Hour}}
	turns := make(chan string, 16)
	runner := newHarnessRunner("pi", cfg)
	runner.factory = func(req symphony.TurnRequest) (harness.Driver, error) {
		drv := newFakeDriver()
		drv.sessionID = "thread-" + req.Harness.Name
		drv.runFn = func(*fakeDriver, string) harness.Outcome {
			turns <- req.Issue.ID + " " + req.Harness.Name
			if req.Harness.Name == "agy" {
				return harness.Outcome{Kind: harness.OutcomeLimitSuspected, WakeAt: time.Now().Add(time.Hour)}
			}
			return harness.Outcome{Kind: harness.OutcomeSettled}
		}
		return drv, nil
	}
	d, err := New(Options{
		Config: cfg, StateDir: filepath.Join(dir, "state"), Machine: "test", WorkflowPath: filepath.Join(dir, "WORKFLOW.md"), Overrides: set,
		Wire: func(a *Assembly) error {
			a.Trackers, a.Runner, a.Gates = []tracker.Tracker{tr}, runner, greenGates{}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("daemon shutdown: %v", err)
		}
	})
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-turns:
			if got != want {
				t.Fatalf("turn = %q, want %q", got, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	add := func(id string) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.issues[id] = tracker.Issue{ID: id, Title: id, Status: "ready"}
	}
	expect("first agy")
	expect("first claude")

	writeText(t, user, "global: {harness: codex-app-server}")
	awaitHarness(t, set, "codex-app-server")
	writeText(t, user, "global: {harness: [")
	time.Sleep(1500 * time.Millisecond) // more than one tick sees the bad edit
	if h := currentHarness(set); h != "codex-app-server" {
		t.Fatalf("invalid YAML replaced the last good overrides with %q", h)
	}
	add("second")
	expect("second codex-app-server")
}

type greenGates struct{}

func (greenGates) Evaluate(context.Context, symphony.GateRequest) (symphony.GateOutcome, error) {
	return symphony.GateOutcome{Verdict: symphony.GateGreen}, nil
}

func currentHarness(set *overrides.Set) string {
	if m, _ := overrides.Merge(set.Layers().Stack(overrides.Target{})); m.Harness != nil {
		return *m.Harness
	}
	return ""
}

func awaitHarness(t *testing.T, set *overrides.Set, want string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); currentHarness(set) != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("overrides edit was never picked up; harness is %q", currentHarness(set))
		}
	}
}

// Without overrides a claimed task must keep following the config file, so a
// restart with another harness moves it.
func TestConfiguredHarnessIsNotPinned(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	cfg := overrideConfig(repo)
	timeout, err := overrides.FromFlags([]string{"supervisor.turn_timeout=2h"}, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := PlanRuns(cfg, overrides.Layers{Flags: timeout})
	if err != nil {
		t.Fatal(err)
	}
	wf := symphony.Workflow{}
	if err := plans[0].apply(&wf); err != nil {
		t.Fatal(err)
	}
	if len(wf.Run.Harnesses) != 0 {
		t.Fatalf("the configured harness was pinned: %v", wf.Run.Harnesses)
	}
	restarted := overrideConfig(repo)
	restarted.Harness = "claude"
	name, one := newHarnessRunner("claude", restarted).harnessFor(symphony.TurnRequest{Run: wf.Run})
	if name != "claude" || one.Supervisor.TurnTimeout != 2*time.Hour {
		t.Fatalf("after restart: %s with turn timeout %s", name, one.Supervisor.TurnTimeout)
	}
}

func TestAnotherModelStartsANewConversation(t *testing.T) {
	t.Parallel()
	r := newHarnessRunner("claude", overrideConfig(t.TempDir()))
	var threads []string
	r.factory = func(req symphony.TurnRequest) (harness.Driver, error) {
		threads = append(threads, req.ThreadID)
		drv := newFakeDriver()
		drv.sessionID = "new"
		drv.runFn = func(*fakeDriver, string) harness.Outcome { return harness.Outcome{Kind: harness.OutcomeSettled} }
		return drv, nil
	}
	req := symphony.TurnRequest{SessionID: "i", Turn: 1, ThreadID: "saved", ThreadHarness: "claude@opus", Harness: symphony.HarnessChoice{Name: "claude", Model: "sonnet"}}
	for _, model := range []string{"sonnet", "opus"} {
		req.Harness.Model = model
		if _, err := r.RunTurn(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		r.CloseSession(t.Context(), "i")
	}
	if !slices.Equal(threads, []string{"", "saved"}) {
		t.Fatalf("threads = %q, want only the same model to resume", threads)
	}
}
