package daemon

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// planOne resolves the only route of a store from the given sources.
func planOne(t *testing.T, workflow, user, local, role string, flags ...string) (RunPlan, error) {
	t.Helper()
	repo, home := t.TempDir(), t.TempDir()
	cfg := overrideConfig(repo)
	writeText(t, cfg.WorkflowPath, workflow)
	writeText(t, filepath.Join(home, overrides.UserFileName), user)
	writeText(t, filepath.Join(repo, overrides.LocalFileName), local)
	if role != "" {
		cfg.Workflows = []config.NamedWorkflow{{Name: role, Label: "l", Path: cfg.WorkflowPath}}
		writeText(t, filepath.Join(cfg.Trackers[0].FormulasDir(), "tests.formula.toml"), "[gate]\ntype = \"shell\"\ncommand = \"true\"\n")
	}
	set, err := overrides.Load(overrides.Options{UserPath: filepath.Join(home, overrides.UserFileName), RepoDir: repo, Flags: flags})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := PlanRuns(cfg, set.Layers())
	if err != nil {
		return RunPlan{}, err
	}
	return plans[0], nil
}

// The two timeouts are compared only after merging. The configured pair is
// 10m of silence and 1h per turn.
func TestTimeoutsAreComparedAfterMerging(t *testing.T) {
	t.Parallel()
	const conflict = "must exceed silence_timeout"
	for name, tc := range map[string]struct {
		workflow, user, local, role string
		flags                       []string
		wantErr                     string
	}{
		"silence above the configured turn":  {user: "global: {supervisor: {silence_timeout: 2h}}", wantErr: conflict},
		"equal":                              {user: "global: {supervisor: {silence_timeout: 1h}}", wantErr: conflict},
		"raised together in different files": {user: "global: {supervisor: {silence_timeout: 2h}}", local: "supervisor: {turn_timeout: 3h}"},
		"conflict between files":             {user: "global: {supervisor: {silence_timeout: 2h}}", local: "supervisor: {turn_timeout: 90m}", wantErr: conflict},
		"flag resolves a conflict":           {user: "global: {supervisor: {silence_timeout: 2h}}", flags: []string{"supervisor.turn_timeout=3h"}},
		"flag conflicts with WORKFLOW.md":    {workflow: "---\nsupervisor: {silence_timeout: 45m}\n---\nx", flags: []string{"supervisor.turn_timeout=30m"}, wantErr: conflict},
		"conflict only in this role":         {user: "roles: {r: {supervisor: {turn_timeout: 5m}}}", role: "r", wantErr: "workflow r: supervisor.turn_timeout (5m0s) " + conflict},
		"conflict only in another role":      {user: "roles: {other: {supervisor: {turn_timeout: 5m}}}", role: "r"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := planOne(t, tc.workflow+"\n", tc.user, tc.local, tc.role, tc.flags...)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A model is checked against the harness it ends up on, which can come from
// another layer.
func TestModelFollowsItsHarnessAcrossLayers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		workflow, user, local string
		flags                 []string
		want                  []symphony.HarnessChoice
		wantErr               string
	}{
		"harness without models drops it": {workflow: "---\nharness: claude\nmodel: opus\n---\nx", user: "global: {harness: codex}", want: []symphony.HarnessChoice{{Name: "codex"}}},
		"flag model on that harness":      {user: "global: {harness: codex}", flags: []string{"model=gpt"}, wantErr: "cannot take a model"},
		"model on the configured harness": {local: "model: m", want: []symphony.HarnessChoice{{Name: "pi", Model: "m"}}},
		"no failover pins no chain":       {workflow: "---\nfallback_harness: [agy]\n---\nx", local: "fallback_harness: []"},
		"failover pins the primary":       {local: "fallback_harness: agy -> pi", want: []symphony.HarnessChoice{{Name: "pi"}, {Name: "agy"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, err := planOne(t, tc.workflow+"\n", tc.user, tc.local, "", tc.flags...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wf := symphony.Workflow{}
			if err := plan.apply(&wf); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(wf.Run.Harnesses, tc.want) {
				t.Errorf("pinned %v, want %v", wf.Run.Harnesses, tc.want)
			}
		})
	}
}

type overridesDaemon struct {
	user    string
	set     *overrides.Set
	logs    *bytes.Buffer
	prepare func(label string) (symphony.Workflow, error)
}

// wireTestOverrides connects override layers to a loop with the named routes,
// all on one workflow, as daemon startup does.
func wireTestOverrides(t *testing.T, user string, roles ...string) *overridesDaemon {
	t.Helper()
	cfg := overrideConfig(t.TempDir())
	writeText(t, cfg.WorkflowPath, "---\nhooks: {before_run: wf}\n---\nx")
	writeText(t, filepath.Join(cfg.Trackers[0].FormulasDir(), "tests.formula.toml"), "[gate]\ntype = \"shell\"\ncommand = \"true\"\n")
	o := &overridesDaemon{user: filepath.Join(t.TempDir(), overrides.UserFileName), logs: &bytes.Buffer{}}
	writeText(t, o.user, user)
	var err error
	if o.set, err = overrides.Load(overrides.Options{UserPath: o.user}); err != nil {
		t.Fatal(err)
	}
	loader, err := symphony.NewLoader(cfg.WorkflowPath, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	loop := &symphony.Loop{WorkflowRoutes: map[string]*symphony.Loader{}}
	for _, role := range roles {
		cfg.Workflows = append(cfg.Workflows, config.NamedWorkflow{Name: role, Label: role, Path: cfg.WorkflowPath})
		loop.WorkflowRoutes[role] = loader
	}
	d := &Daemon{log: slog.New(slog.NewTextHandler(o.logs, nil)), opts: Options{Config: cfg, WorkflowPath: cfg.WorkflowPath, Overrides: o.set}}
	if err := (&loopBuilder{d: d, loader: loader, loop: loop}).wireOverrides(cfg.Workflows); err != nil {
		t.Fatal(err)
	}
	o.prepare = func(label string) (symphony.Workflow, error) { return loop.PrepareWorkflow(label, *loader.Current()) }
	return o
}

// One edit can be invalid for several routes. Each scan retries it, and must
// not report another route's version of the same problem as news.
func TestEditInvalidForSeveralRoutesIsLoggedOnce(t *testing.T) {
	t.Parallel()
	o := wireTestOverrides(t, "global: {max_turns: 3}", "a", "b", "c", "d", "e", "f")
	writeText(t, o.user, "global: {supervisor: {turn_timeout: 1m}}")
	for range 30 {
		o.set.Refresh()
	}
	if n := strings.Count(o.logs.String(), "keeping last-good"); n != 1 {
		t.Errorf("one bad edit logged %d times\n%s", n, o.logs)
	}
	if wf, err := o.prepare("f"); err != nil || wf.MaxTurns != 3 {
		t.Errorf("claim after a bad edit: max_turns %d, %v; want the last good 3", wf.MaxTurns, err)
	}
}

// An edit reaches later claims of its own role only, and never a workflow
// that was already claimed.
func TestReloadedOverridesApplyFromTheNextClaim(t *testing.T) {
	t.Parallel()
	const content = "global: {env: {A: '1'}}\nroles: {b: {hooks: {before_run: 'b1'}, supervisor: {turn_timeout: 2h}}}"
	o := wireTestOverrides(t, content, "a", "b")
	claim := func(label string) symphony.Workflow {
		t.Helper()
		wf, err := o.prepare(label)
		if err != nil {
			t.Fatal(err)
		}
		return wf
	}
	check := func(when string, wf symphony.Workflow, hook, env string, turn time.Duration) {
		t.Helper()
		if wf.Hooks[symphony.HookBeforeRun] != hook || !slices.Equal(wf.Run.Env, []string{env}) || wf.Run.TurnTimeout != turn {
			t.Errorf("%s: hooks %q env %q turn %s; want %q %q %s", when, wf.Hooks, wf.Run.Env, wf.Run.TurnTimeout, hook, env, turn)
		}
	}
	a, b := claim("a"), claim("b")
	check("role a", a, "wf", "A=1", 0)
	check("role b", b, "b1", "A=1", 2*time.Hour)

	writeText(t, o.user, "global: {env: {A: '2'}}\nroles: {b: {hooks: {before_run: ''}}}")
	o.set.Refresh()
	check("role a after the edit", claim("a"), "wf", "A=2", 0)
	check("role b after the edit", claim("b"), "", "A=2", 0)
	check("role a claimed before", a, "wf", "A=1", 0)
	check("role b claimed before", b, "b1", "A=1", 2*time.Hour)
	if _, err := o.prepare("unknown"); err == nil {
		t.Error("a label without a workflow was accepted")
	}
}
