package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

const (
	ghRunGate  = "[gate]\ntype = \"gh:run\"\npr = \"17\"\n"
	ghPRGate   = "[gate]\ntype = \"gh:pr\"\npr = \"17\"\n"
	reviewGate = "[gate]\ntype = \"review\"\nreviewer = \"codex\"\n"
)

// addGate adds a formula beside the fixture's shell gate.
func addGate(t *testing.T, tracker, name, body string) {
	t.Helper()
	path := filepath.Join(tracker, ".beads", "formulas", name+".formula.toml")
	must(t, os.WriteFile(path, []byte(body), 0o600))
}

// onPATH is a lookPath that finds only the named programs.
func onPATH(names ...string) func(string) (string, error) {
	return func(name string) (string, error) {
		if slices.Contains(names, name) {
			return "/fake/" + name, nil
		}
		return "", errors.New(name + " not found")
	}
}

func gateToolRows(rs []checkResult) []checkResult {
	return slices.DeleteFunc(slices.Clone(rs), func(r checkResult) bool { return r.Name != gateToolsCheck })
}

func TestCheckGateTools(t *testing.T) {
	t.Parallel()
	loggedIn := func(context.Context, string) error { return nil }
	loggedOut := func(context.Context, string) error { return errors.New("exit status 1") }
	type row struct{ status, detail, fix string }
	for name, tc := range map[string]struct {
		gates  map[string]string
		path   []string
		ghAuth func(context.Context, string) error
		want   []row
	}{
		"shell gates only": {ghAuth: loggedOut},
		"gh ready": {
			gates: map[string]string{"ci": ghRunGate}, path: []string{"gh"}, ghAuth: loggedIn,
			want: []row{{statusOK, "gh at /fake/gh", ""}},
		},
		"gh missing for gh:run": {
			gates: map[string]string{"ci": ghRunGate}, ghAuth: loggedIn,
			want: []row{{statusFail, "not on PATH", "not on worker hosts"}},
		},
		"gh missing for gh:pr": {
			gates: map[string]string{"merged": ghPRGate}, ghAuth: loggedIn,
			want: []row{{statusFail, "not on PATH", "install gh"}},
		},
		"gh logged out": {
			gates: map[string]string{"ci": ghRunGate}, path: []string{"gh"}, ghAuth: loggedOut,
			want: []row{{statusWarn, "need a GitHub login", "gh auth login"}},
		},
		"no login probe": {
			gates: map[string]string{"ci": ghRunGate}, path: []string{"gh"},
			want: []row{{statusOK, "gh at /fake/gh", ""}},
		},
		"reviewer ready": {
			gates: map[string]string{"review": reviewGate}, path: []string{"codex"},
			want: []row{{statusOK, "reviewer at /fake/codex", ""}},
		},
		"reviewer missing": {
			gates: map[string]string{"review": reviewGate}, path: []string{"gh"},
			want: []row{{statusFail, `needs "codex"`, "install the reviewer"}},
		},
		"reviewer command replaces the CLI": {
			gates: map[string]string{"review": reviewGate + "command = \"'my reviewer' --json\"\n"}, path: []string{"my reviewer"},
			want: []row{{statusOK, "reviewer at /fake/my reviewer", ""}},
		},
		"reviewer command from the workspace": {
			gates: map[string]string{"review": reviewGate + "command = \"./scripts/review.sh\"\n"},
			want:  []row{{statusOK, "comes from the workspace", ""}},
		},
		"reviewer command without an executable": {
			gates: map[string]string{"review": reviewGate + "command = \"'' --json\"\n"},
			want:  []row{{statusFail, "gate review:", "`command`"}},
		},
		"one line when everything is ready": {
			gates: map[string]string{"ci": ghRunGate, "merged": ghPRGate, "review": reviewGate}, path: []string{"gh", "codex"}, ghAuth: loggedIn,
			want: []row{{statusOK, "gh at /fake/gh; reviewer at /fake/codex", ""}},
		},
		"one line per problem": {
			gates: map[string]string{"ci": ghRunGate, "review": reviewGate}, path: []string{"gh"}, ghAuth: loggedOut,
			want: []row{{statusWarn, "GitHub login", ""}, {statusFail, `"codex"`, ""}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newDoctorFixture(t, "")
			for formula, body := range tc.gates {
				addGate(t, f.tracker, formula, body)
			}
			f.env.lookPath, f.env.ghAuth = onPATH(tc.path...), tc.ghAuth
			got := checkGateTools(t.Context(), f.env, "", []*config.Config{f.cfg})
			if len(got) != len(tc.want) {
				t.Fatalf("got %+v, want %d line(s)", got, len(tc.want))
			}
			for i, want := range tc.want {
				if got[i].Name != gateToolsCheck || got[i].Status != want.status ||
					!strings.Contains(got[i].Detail, want.detail) || !strings.Contains(got[i].Fix, want.fix) {
					t.Errorf("line %d = %+v, want %+v", i, got[i], want)
				}
			}
		})
	}
}

// A probe that outlives its deadline leaves the login unknown, which is not
// the same as being logged out.
func TestCheckGateToolsReportsHungLoginProbe(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	f.env.lookPath = onPATH("gh")
	f.env.ghAuth = func(ctx context.Context, _ string) error { return ctx.Err() }
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	got := checkGH(ctx, f.env, "")
	if len(got) != 1 || got[0].Status != statusWarn || !strings.Contains(got[0].Detail, "did not answer") {
		t.Errorf("hung probe = %+v, want one warning that the login is unknown", got)
	}
}

func TestDoctorGateToolsFromStagesAndRoutes(t *testing.T) {
	t.Parallel()
	t.Run("stage gates", func(t *testing.T) {
		t.Parallel()
		f := newDoctorFixture(t, "")
		front := "---\nstages: [{id: ship, gates: {checks: [{type: 'gh:pr', pr: '17'}]}}]\n---\nWork."
		must(t, os.WriteFile(filepath.Join(f.tracker, "WORKFLOW.md"), []byte(front), 0o600))
		f.env.lookPath = onPATH("bd")
		r := doctorResult(t, diagnose(t.Context(), f.env, f.configPath), gateToolsCheck)
		if r.Status != statusFail || !strings.Contains(r.Detail, "gh") {
			t.Errorf("gate-tools = %+v, want fail for the stage's gh gate", r)
		}
	})
	t.Run("named workflow gate_dir", func(t *testing.T) {
		t.Parallel()
		f := newDoctorFixture(t, "workflows:\n  - {name: Ship, label: ship, path: proj/WORKFLOW.md, gate_dir: ship-gates}\n")
		dir := filepath.Join(filepath.Dir(f.configPath), "ship-gates")
		must(t, os.MkdirAll(dir, 0o750))
		must(t, os.WriteFile(filepath.Join(dir, "ci.formula.toml"), []byte(ghRunGate), 0o600))
		f.env.lookPath = onPATH("bd")
		r := doctorResult(t, diagnose(t.Context(), f.env, f.configPath), gateToolsCheck)
		if r.Status != statusFail {
			t.Errorf("gate-tools = %+v, want fail for the route's gh gate", r)
		}
	})
	t.Run("shell gates add no line", func(t *testing.T) {
		t.Parallel()
		f := newDoctorFixture(t, "")
		if got := gateToolRows(diagnose(t.Context(), f.env, f.configPath)); len(got) != 0 {
			t.Errorf("unexpected gate-tools lines %+v", got)
		}
	})
}

func TestDoctorGateToolsComparesUnitPATH(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	addGate(t, f.tracker, "ci", ghRunGate)
	addGate(t, f.tracker, "review", reviewGate)
	f.env.lookPath = onPATH("bd", "gh", "codex")
	dir := t.TempDir()
	unitPath := f.env.sys.unitPath("systemd", "")
	must(t, os.MkdirAll(filepath.Dir(unitPath), 0o750))
	install := func(cfg string) {
		unit, err := renderUnit("systemd", unitParams{Binary: "/b/lambe", Config: cfg, Path: dir})
		must(t, err)
		must(t, os.WriteFile(unitPath, []byte(unit), 0o600))
	}
	rows := func() []checkResult { return gateToolRows(diagnose(t.Context(), f.env, f.configPath)) }

	install(f.configPath)
	got := rows()
	if len(got) != 2 {
		t.Fatalf("got %+v, want a warning each for gh and codex", got)
	}
	for i, tool := range []string{`"gh"`, `"codex"`} {
		if got[i].Status != statusWarn || !strings.Contains(got[i].Detail, tool) || !strings.Contains(got[i].Detail, dir) || !strings.Contains(got[i].Fix, "--path") {
			t.Errorf("line %d = %+v, want a unit PATH warning for %s", i, got[i], tool)
		}
	}

	// The service check already reports a unit for another config.
	install(f.configPath + "-other")
	if got := rows(); len(got) != 1 || got[0].Status != statusOK {
		t.Errorf("unit for another config: %+v, want ok", got)
	}

	install(f.configPath)
	for _, tool := range []string{"gh", "codex"} {
		must(t, os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"), 0o600))
		must(t, os.Chmod(filepath.Join(dir, tool), 0o700)) // #nosec G302 -- test fixture must be executable
	}
	if got := rows(); len(got) != 1 || got[0].Status != statusOK {
		t.Errorf("tools on the unit PATH: %+v, want ok", got)
	}
}

func TestCheckGateToolsReviewNeedsLocalWorkspaces(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "worker: {local: false}\nhosts:\n  - {name: box, transport: ssh, worker: true}\n")
	addGate(t, f.tracker, "ci", ghRunGate)
	f.env.lookPath = onPATH("gh", "codex")
	stores := []*config.Config{f.cfg}
	if got := checkGateTools(t.Context(), f.env, "", stores); len(got) != 1 || got[0].Status != statusOK {
		t.Errorf("gh gate with remote runs = %+v, want ok", got)
	}
	addGate(t, f.tracker, "review", reviewGate)
	got := checkGateTools(t.Context(), f.env, "", stores)
	if len(got) != 1 || got[0].Status != statusFail || !strings.Contains(got[0].Detail, "worker.local") {
		t.Errorf("review gate with remote runs = %+v, want fail", got)
	}
}

func TestCheckGateToolsGroupsStores(t *testing.T) {
	t.Parallel()
	store := func(name, body string) *config.Config {
		f := newDoctorFixture(t, "")
		if body != "" {
			addGate(t, f.tracker, "extra", body)
		}
		one := *f.cfg
		one.Store = name
		return &one
	}
	probes := 0
	e := doctorEnv{
		lookPath: onPATH("gh"),
		ghAuth: func(context.Context, string) error {
			probes++
			return errors.New("exit status 1")
		},
	}
	got := checkGateTools(t.Context(), e, "", []*config.Config{store("api", ghRunGate), store("docs", ""), store("web", ghPRGate)})
	if len(got) != 1 || got[0].Status != statusWarn || !strings.HasPrefix(got[0].Detail, "2 stores: ") {
		t.Errorf("shared problem = %+v, want one line for both stores", got)
	}
	if probes != 1 {
		t.Errorf("probed the login %d times, want once", probes)
	}
	got = checkGateTools(t.Context(), e, "", []*config.Config{store("api", reviewGate), store("docs", "")})
	if len(got) != 1 || got[0].Status != statusFail || !strings.HasPrefix(got[0].Detail, "api: ") {
		t.Errorf("one affected store = %+v, want it named", got)
	}
}

func TestReviewerExecutable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ reviewer, command, want string }{
		{"codex", "", "codex"},
		{"claude", "", "claude"},
		{"ce-code-review", "", "ce-code-review"},
		{"codex", "review --json", "review"},
		{"codex", "  /opt/bin/review\t--json", "/opt/bin/review"},
		{"codex", `"/opt/my tools/review" --json`, "/opt/my tools/review"},
		{"codex", `/opt/my\ tools/review --json`, "/opt/my tools/review"},
		{"codex", `'/opt/a\b' x`, `/opt/a\b`},
		{"codex", `/opt/"it's"/review`, "/opt/it's/review"},
		{"codex", `'' --json`, ""},
		{"nope", "", ""},
	} {
		got, err := reviewerExecutable(gate.Config{Kind: gate.KindReview, Command: tc.command, Reviewer: symphony.HarnessChoice{Name: tc.reviewer}})
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("reviewer %q command %q = %q, %v; want %q", tc.reviewer, tc.command, got, err, tc.want)
		}
	}
}

func TestDoctorGatesFixNamesBadGateSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)

	writeWorkflow := func(t *testing.T, path, front string) {
		t.Helper()
		must(t, os.WriteFile(path, []byte("---\n"+front+"\n---\nWork."), 0o600))
	}
	badReview := "gates: {checks: [{type: review, reviewer: mystery}]}"
	badCommand := "gates: {checks: [{type: shell, command: [go, test]}]}"
	cases := []struct {
		name       string
		extra      string
		setup      func(*testing.T, *doctorFixture)
		wantDetail []string
		wantFix    []string
		addGate    bool
	}{
		{
			name: "missing gate suggests adding one",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				must(t, os.Remove(filepath.Join(f.tracker, ".beads", "formulas", "g.formula.toml")))
			},
			wantDetail: []string{"no completion gate configured"},
			wantFix:    []string{"[gate]", `type = "shell"`, `command = "`},
			addGate:    true,
		},
		{
			name: "bad formula names its file",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				addGate(t, f.tracker, "bad", "formula = \"bad\"\nversion = 1\ntype = \"workflow\"\n[gate]\ntype = \"review\"\nreviewer = \"mystery\"\n")
			},
			wantDetail: []string{"bad.formula.toml", "unknown reviewer harness"},
			wantFix:    []string{"bad.formula.toml", "unknown reviewer harness"},
		},
		{
			name: "bad workflow gates quote the parser error and file",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				writeWorkflow(t, f.cfg.WorkflowPath, badReview)
			},
			wantDetail: []string{"WORKFLOW.md", "unknown reviewer harness"},
			wantFix:    []string{"WORKFLOW.md", "unknown reviewer harness"},
		},
		{
			name: "bad workflow command names its file",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				writeWorkflow(t, f.cfg.WorkflowPath, badCommand)
			},
			wantDetail: []string{"WORKFLOW.md", "gates.checks[0].command must be a string"},
			wantFix:    []string{"WORKFLOW.md", "gates.checks[0].command must be a string"},
		},
		{
			name:  "bad named workflow names its own file",
			extra: "workflows:\n  - {name: Review, label: review, path: REVIEW.md}\n",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				writeWorkflow(t, f.cfg.Workflows[0].Path, badReview)
			},
			wantDetail: []string{"REVIEW.md", "unknown reviewer harness"},
			wantFix:    []string{"REVIEW.md", "unknown reviewer harness"},
		},
		{
			name: "bad override gates name the override file",
			setup: func(t *testing.T, f *doctorFixture) {
				t.Helper()
				path := filepath.Join(f.tracker, ".lambe.local.yaml")
				must(t, os.WriteFile(path, []byte(badCommand+"\n"), 0o600))
			},
			wantDetail: []string{".lambe.local.yaml", "gates.checks[0].command must be a string"},
			wantFix:    []string{".lambe.local.yaml", "gates.checks[0].command must be a string"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDoctorFixture(t, tc.extra)
			tc.setup(t, f)
			r := doctorResult(t, diagnose(t.Context(), f.env, f.configPath), "gates")
			if r.Status != statusFail {
				t.Fatalf("gates = %+v, want fail", r)
			}
			for _, want := range tc.wantDetail {
				if !strings.Contains(r.Detail, want) {
					t.Errorf("detail %q missing %q", r.Detail, want)
				}
			}
			for _, want := range tc.wantFix {
				if !strings.Contains(r.Fix, want) {
					t.Errorf("fix %q missing %q", r.Fix, want)
				}
			}
			if !tc.addGate && strings.Contains(r.Fix, "add a [gate]") {
				t.Errorf("bad gate fix suggests adding a formula: %q", r.Fix)
			}
		})
	}
}
