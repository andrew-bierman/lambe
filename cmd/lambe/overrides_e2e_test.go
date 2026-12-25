package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// These tests drive the real binary with an overrides.yaml in its user config
// directory. The agents are fakecli, which appends "protocol model extra-env"
// to runs.log for every prompt it gets.

// overrideProfiles configures two fake agents. The config file itself picks
// fake-claude, without a model.
func overrideProfiles() string {
	return fmt.Sprintf(`harness: fake-claude
harnesses:
  - {name: fake-agy, driver: agy, command: [%q, agy]}
  - {name: fake-claude, driver: claude, command: [%q, claude]}
`, cliBin, cliBin)
}

func newOverrideRig(t *testing.T, gate string, env ...string) *supervisionRig {
	t.Helper()
	return newHarnessRig(t, overrideProfiles, gate, append([]string{"LAMBE_FAKE_E2E=1", "LAMBE_FAKE_QUIET=0s"}, env...)...)
}

func (r *supervisionRig) overridesPath() string {
	return filepath.Join(r.root, "home", "lambe", overrides.UserFileName)
}

// writeOverrides replaces overrides.yaml in one step, so no reader sees half
// of it.
func (r *supervisionRig) writeOverrides(body string) {
	r.t.Helper()
	path := r.overridesPath()
	must(r.t, os.MkdirAll(filepath.Dir(path), 0o700))
	r.write(path+".next", body)
	must(r.t, os.Rename(path+".next", path))
}

// fakeRecord returns the lines of one of the fake agent's record files.
func (r *supervisionRig) fakeRecord(name string) []string {
	raw, _ := os.ReadFile(filepath.Join(r.root, "fake", name)) // #nosec G304 -- temp dir
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

func (r *supervisionRig) waitLogCount(text string, count int) {
	r.t.Helper()
	r.waitFor(300*time.Second, 50*time.Millisecond, fmt.Sprintf("%d of %q in the log", count, text), func() bool {
		return strings.Count(r.logText(), text) >= count
	})
}

// lambeCommand runs one command to completion and returns its output and exit code.
func (r *supervisionRig) lambeCommand(args ...string) (stdout, stderr string, code int) {
	r.t.Helper()
	var errOut strings.Builder
	cmd := exec.CommandContext(r.t.Context(), lambeBin, args...) // #nosec G204 -- binary built by this test
	cmd.Dir, cmd.Env, cmd.Stderr = r.root, r.env, &errOut
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		r.t.Fatal(err)
	}
	return string(out), errOut.String(), cmd.ProcessState.ExitCode()
}

// Editing overrides.yaml under a live daemon. The first task is held inside
// its own completion gate while the file changes twice, so its retry would
// show any setting that leaked into a claimed task.
func TestE2EOverridesHotReloadAppliesFromTheNextClaim(t *testing.T) {
	t.Parallel()
	rig := newOverrideRig(t, "echo formula >> $LAMBE_FAKE_DIR/gates.log; test -f done.txt")
	settings := func(harness, value, hold string) string {
		return fmt.Sprintf(`global:
  harness: %s
  model: %[2]s-model
  env: {LAMBE_FAKE_EXTRA: %[2]s}
  agent: {max_retry_backoff_ms: 200}
  gates:
    check_timeout: 20m
    checks:
      - {name: check, type: shell, command: 'echo %[2]s >> "$LAMBE_FAKE_DIR/gates.log"; %[3]stest -f done.txt'}
`, harness, value, hold)
	}
	// The loop also ends when the test directory goes away.
	rig.writeOverrides(settings("fake-agy", "one", `while test -d "$LAMBE_FAKE_DIR" && ! test -f "$LAMBE_FAKE_DIR/release"; do sleep 0.1; done; `))
	cmd := rig.start("only")
	rig.waitFor(300*time.Second, 50*time.Millisecond, "the first task in its gate", func() bool {
		return slices.Equal(rig.fakeRecord("gates.log"), []string{"one"})
	})

	rig.writeOverrides(settings("fake-claude", "two", ""))
	rig.waitLogCount("overrides reloaded", 1)
	rig.writeOverrides("global: {harness: fake-agy, no_such_key: 1}\n")
	rig.waitLogCount("overrides reload rejected, keeping last-good", 1)
	second := rig.addIssue("sup-second", "claimed after the edits")
	rig.waitIssuesClosed(300*time.Second, second)

	// Deleting the invalid file drops the overrides altogether.
	must(t, os.Remove(rig.overridesPath()))
	rig.waitLogCount("overrides reloaded", 2)
	third := rig.addIssue("sup-third", "claimed without overrides")
	rig.waitIssuesClosed(300*time.Second, third)

	rig.release()
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, cmd)
	if got, want := rig.fakeRecord("runs.log"), []string{
		"agy one-model one",
		"claude two-model two",
		"claude - -",
		"agy one-model one", // the retry of the first task
	}; !slices.Equal(got, want) {
		t.Errorf("agent runs = %q, want %q", got, want)
	}
	if got, want := rig.fakeRecord("gates.log"), []string{"one", "two", "formula", "one"}; !slices.Equal(got, want) {
		t.Errorf("gates = %q, want %q", got, want)
	}
	if n := strings.Count(rig.logText(), "overrides reload rejected"); n != 1 {
		t.Errorf("one invalid edit was reported %d times", n)
	}
	if t.Failed() {
		t.Log(rig.logText())
	}
}

// One daemon, two stores and two roles: every task must get the settings of
// its own project, store and role, in the agent process and in its hooks.
func TestE2EOverridesScopeToProjectStoreAndRole(t *testing.T) {
	t.Parallel()
	// The stores' own gate never passes, so a closed task proves the override
	// gate was used.
	const redGate = "[gate]\ntype = \"shell\"\ncommand = \"false\"\n"
	api := newOverrideRig(t, "false")
	webRepo := filepath.Join(api.root, "web")
	must(t, os.MkdirAll(webRepo, 0o750))
	initWeb := exec.CommandContext(t.Context(), "bd", "init", "--prefix", "sup", "--non-interactive")
	initWeb.Dir, initWeb.Env = webRepo, api.env
	if out, err := initWeb.CombinedOutput(); err != nil {
		t.Fatalf("bd init: %v: %s", err, out)
	}
	requireTracker(t, webRepo, api.env)
	formulas := filepath.Join(webRepo, ".beads", "formulas")
	must(t, os.MkdirAll(formulas, 0o750))
	api.write(filepath.Join(formulas, "done.formula.toml"), redGate)
	local, err := tracker.NewLocal("", webRepo, "lambe@e2e")
	must(t, err)
	web := *api
	web.local = local

	workflow := filepath.Join(api.repo, "WORKFLOW.md")
	api.write(api.cfg, overrideProfiles()+fmt.Sprintf(`multiplex: {enable: true}
trackers:
  - {name: api, type: repo, path: %q}
  - {name: web, type: repo, path: %q}
workflows:
  - {name: Review, label: "lambe:review", path: %q}
  - {name: Build, label: "lambe:build", path: %q}
supervisor:
`, api.repo, webRepo, workflow, workflow)+defaultSupervisor)

	hook := func(text string) string {
		return strconv.Quote(fmt.Sprintf("echo %s >> '%s'", text, filepath.Join(api.root, "fake", "hooks.log")))
	}
	api.writeOverrides(fmt.Sprintf(`global:
  model: global-model
  env: {LAMBE_FAKE_EXTRA: global}
  hooks: {before_run: %s}
  gates: {checks: [{name: ok, type: shell, command: "true"}]}
projects:
  %q:
    env: {LAMBE_FAKE_EXTRA: api-project}
    roles:
      Review: {model: api-review-model}
stores:
  web:
    harness: fake-agy
    hooks: {before_run: %s}
    roles:
      Build: {env: {LAMBE_FAKE_EXTRA: web-build}}
roles:
  Build: {model: build-model}
`, hook("before-global"), api.repo, hook("before-web")))
	// The checkout's own file adds a hook, but loses to overrides.yaml.
	api.write(filepath.Join(webRepo, overrides.LocalFileName),
		"env: {LAMBE_FAKE_EXTRA: checkout}\nhooks: {after_run: "+hook("after-checkout")+"}\n")

	queue := func(r *supervisionRig, role string) string {
		t.Helper()
		issue, err := r.local.EnsureIssue(t.Context(), "sup-"+role, tracker.IssueSpec{
			Title: role, Priority: 2, Labels: []string{"lambe:" + role},
		})
		must(t, err)
		return issue.ID
	}
	apiIssues := []string{queue(api, "review"), queue(api, "build")}
	webIssues := []string{queue(&web, "review"), queue(&web, "build")}
	cmd := api.start("only")
	api.waitIssuesClosed(300*time.Second, apiIssues...)
	web.waitIssuesClosed(300*time.Second, webIssues...)
	stopDaemon(t, cmd)

	runs := api.fakeRecord("runs.log")
	slices.Sort(runs)
	if want := []string{
		"agy - global",              // web Review: another harness drops the global model
		"agy build-model web-build", // web Build
		"claude api-review-model api-project",
		"claude build-model api-project",
	}; !slices.Equal(runs, want) {
		t.Errorf("agent runs = %q, want %q", runs, want)
	}
	hooks := api.fakeRecord("hooks.log")
	slices.Sort(hooks)
	if want := []string{"after-checkout", "after-checkout", "before-global", "before-global", "before-web", "before-web"}; !slices.Equal(hooks, want) {
		t.Errorf("hooks = %q, want %q", hooks, want)
	}
	if t.Failed() {
		t.Log(api.logText())
	}
}

// With no earlier version to fall back on, an invalid file stops `lambe run`
// before it claims anything, and doctor names the same problem.
func TestE2EInvalidOverridesStopStartup(t *testing.T) {
	t.Parallel()
	rig := newOverrideRig(t, "test -f done.txt")
	doctorRow := func() (row checkResult) {
		t.Helper()
		out, stderr, _ := rig.lambeCommand("doctor", "--config", rig.cfg, "--json")
		var rows []checkResult
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatalf("doctor output: %v\n%s%s", err, out, stderr)
		}
		i := slices.IndexFunc(rows, func(r checkResult) bool { return r.Name == "overrides" })
		if i < 0 {
			t.Fatalf("no overrides row in %s", out)
		}
		return rows[i]
	}
	if row := doctorRow(); row.Status != statusSkip {
		t.Errorf("doctor without a file: %+v", row)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"unparsable", "global: {harness: [", overrides.UserFileName},
		{"unknown key", "global: {no_such_key: 1}", "no_such_key"},
		{"unknown harness in a fallback", "stores: {local: {fallback_harness: [nope]}}", "unknown harness"},
		{"unset variable", "global: {env: {A: $LAMBE_E2E_UNSET}}", "LAMBE_E2E_UNSET"},
	} {
		rig.writeOverrides(tc.body)
		_, stderr, code := rig.lambeCommand("run", "--config", rig.cfg)
		if code != 1 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: run exited %d, want 1 naming %q:\n%s", tc.name, code, tc.want, stderr)
		}
		if row := doctorRow(); row.Status != statusFail || !strings.Contains(row.Detail, tc.want) || row.Fix == "" {
			t.Errorf("%s: doctor row %+v, want a failure naming %q", tc.name, row, tc.want)
		}
	}
	if pids, _ := rig.spawns(); len(pids) != 0 {
		t.Errorf("%d agents were prompted", len(pids))
	}
	issues, err := rig.local.Dispatchable(t.Context(), tracker.DispatchQuery{IDs: []string{rig.issueID}, Statuses: []tracker.Status{tracker.StatusOpen}})
	if err != nil || len(issues) != 1 || issues[0].Assignee != "" {
		t.Errorf("the task did not stay open and unclaimed: %+v, %v", issues, err)
	}

	rig.writeOverrides("global: {harness: fake-agy, model: m, fallback_harness: [fake-claude, claude]}")
	row := doctorRow()
	if !strings.Contains(row.Detail, "fake-agy (m) -> fake-claude -> claude") || (row.Status != statusOK && row.Status != statusWarn) {
		t.Errorf("doctor row for a valid chain: %+v", row)
	}
}

// Every harness of the chain is out of quota. The task is parked until the
// first one is back, at no cost in attempts, and a restarted daemon leaves it
// parked instead of asking the providers again.
func TestE2EExhaustedFailoverDefersAcrossRestart(t *testing.T) {
	t.Parallel()
	rig := newOverrideRig(t, "test -f done.txt", "LAMBE_FAKE_LIMITED=agy claude")
	rig.writeOverrides("global: {harness: fake-agy, fallback_harness: [{harness: fake-claude, model: spare}]}")
	started := time.Now()
	cmd := rig.start("first")
	rig.waitLogCount("turn deferred, attempt preserved", 1)
	stopDaemon(t, cmd)

	// The second life takes another task, which shows it scans for work.
	rig.env = append(rig.env, "LAMBE_FAKE_LIMITED=")
	cmd = rig.start("second")
	other := rig.addIssue("sup-other", "work for the second life")
	rig.waitIssuesClosed(300*time.Second, other)
	stopDaemon(t, cmd)

	if got, want := rig.fakeRecord("runs.log"), []string{"agy - -", "claude spare -", "agy - -"}; !slices.Equal(got, want) {
		t.Errorf("agent runs = %q, want one round over the chain and one run of the other task %q", got, want)
	}
	if n := strings.Count(rig.logText(), "every harness in the fallback chain is limited; deferring"); n != 1 {
		t.Errorf("exhaustion was reported %d times", n)
	}
	show := exec.CommandContext(t.Context(), "bd", "show", rig.issueID, "--json") // #nosec G204 -- issue created by this test
	show.Dir, show.Env = rig.repo, rig.env
	out, err := show.Output()
	must(t, err)
	var saved []struct {
		Status     string    `json:"status"`
		DeferUntil time.Time `json:"defer_until"`
	}
	if err := json.Unmarshal(out, &saved); err != nil || len(saved) != 1 || saved[0].Status != "deferred" {
		t.Fatalf("the task did not stay deferred (%v): %s", err, out)
	}
	// agy names a reset in 2h. claude names none, so its default wait is shorter.
	if wake := saved[0].DeferUntil; !wake.After(started) || wake.After(started.Add(90*time.Minute)) {
		t.Errorf("wakes at %s, want the first reset of the chain, well before agy's 2h", wake)
	}
	if attempts, err := rig.local.Attempts(t.Context(), rig.issueID); err != nil || len(attempts) != 1 {
		t.Errorf("attempts = %+v, %v; provider limits must not use them up", attempts, err)
	}
}
