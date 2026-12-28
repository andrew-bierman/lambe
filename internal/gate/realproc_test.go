package gate_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// These tests judge gates through real processes: sh, git, bd, and a gh
// executable on PATH.

// putGh installs body as the gh executable found first on PATH.
func putGh(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	var err error
	proc.WithForkLock(func() {
		err = os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+body+"\n"), 0o700) //nolint:gosec // G306: the fake gh must be executable.
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// sanitizedGitEnv removes inherited GIT_* repository-selection variables so
// fixture git commands operate on their temp repo, not the caller's checkout.
func sanitizedGitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	return out
}

// unsetGitRepoEnv clears inherited repository-selection variables for the rest
// of the test. Fake tools (gh) spawned by the runner inherit the process env,
// so leaving GIT_DIR set would make their git queries read the operator's
// checkout instead of the fixture repository.
func unsetGitRepoEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_PREFIX", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
	} {
		value, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		key, value := key, value
		t.Cleanup(func() { _ = os.Setenv(key, value) })
	}
}

// gitCheckout creates a repository with one commit and returns its HEAD.
func gitCheckout(t *testing.T) (dir string, commit func() string) {
	t.Helper()
	unsetGitRepoEnv(t)
	dir = t.TempDir()
	git := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- fixed test arguments
		cmd.Dir = dir
		cmd.Env = sanitizedGitEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	return dir, func() string {
		git("commit", "-q", "--allow-empty", "-m", "work")
		return git("rev-parse", "HEAD")
	}
}

func judge(t *testing.T, formula, workspace string) symphony.GateOutcome {
	t.Helper()
	formulas := t.TempDir()
	writeFormula(t, formulas, "gate", formula)
	r := newTestRunner(t, formulas, newFakeHub(), newMemKV(), gate.OsExec, nil)
	req := gateReq(testIssue(), 1, "r1")
	req.Workspace = workspace
	out, err := r.Evaluate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRealGhRunGateFollowsThePRHead pushes a second commit after the first
// went green: runs of the old head must not certify the new one. gh also
// writes a warning to stderr, as it does behind a version-manager shim.
func TestRealGhRunGateFollowsThePRHead(t *testing.T) {
	checkout, commit := gitCheckout(t)
	runs := t.TempDir()
	putGh(t, `echo 'mise WARN a newer gh is available' >&2
case "$1 $2" in
"pr view") printf '{"headRefOid":"%s"}\n' "$(git rev-parse HEAD)" ;;
"run list") cat "`+runs+`/$4" 2>/dev/null || echo '[]' ;;
*) exit 2 ;;
esac`)
	report := func(sha, body string) {
		if err := os.WriteFile(filepath.Join(runs, sha), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	formula := "type = \"gh:run\"\npr = \"17\""

	report(commit(), `[{"status":"completed","conclusion":"success"}]`)
	if out := judge(t, formula, checkout); out.Verdict != symphony.GateGreen {
		t.Fatalf("green head: %+v, want green", out)
	}
	head := commit()
	for _, tc := range []struct {
		name, runs string
		want       symphony.GateVerdict
	}{
		{"no runs for the new head", `[]`, symphony.GateErr},
		{"queued", `[{"status":"queued","conclusion":""}]`, symphony.GateErr},
		{"all skipped", `[{"status":"completed","conclusion":"skipped"}]`, symphony.GateErr},
		{"approval needed", `[{"status":"completed","conclusion":"action_required"},{"status":"completed","conclusion":"success"}]`, symphony.GateErr},
		{"cancelled", `[{"status":"completed","conclusion":"success"},{"status":"completed","conclusion":"cancelled"}]`, symphony.GateRed},
	} {
		report(head, tc.runs)
		if out := judge(t, formula, checkout); out.Verdict != tc.want {
			t.Errorf("%s: %+v, want verdict %d", tc.name, out, tc.want)
		}
	}
}

// TestRealGhFailuresNeverDecideAGate covers a gh that breaks: neither a green
// nor a red may come out of it, whatever it printed.
func TestRealGhFailuresNeverDecideAGate(t *testing.T) {
	merged := `echo '{"state":"MERGED","status":"completed","conclusion":"success"}'`
	for name, body := range map[string]string{
		"success printed, then exit 1": merged + "; exit 1",
		"killed after printing":        merged + "; kill -9 $$",
		"nothing printed":              "exit 0",
		"cut short":                    `printf '{"state":"MERGED","status":"completed","conclusion":"succ'`,
		"null":                         "echo null",
		"answer on stderr only":        merged + " >&2",
		"two documents":                merged + "; " + merged,
	} {
		t.Run(name, func(t *testing.T) {
			putGh(t, body)
			for _, formula := range []string{"type = \"gh:pr\"\npr = \"17\"", "type = \"gh:run\"\nref = \"123\"", "type = \"gh:run\"\npr = \"17\""} {
				if out := judge(t, formula, t.TempDir()); out.Verdict != symphony.GateErr {
					t.Errorf("%q: %+v, want a gate error", formula, out)
				}
			}
		})
	}
}

// TestBlankShellCommandIsNotAGate: sh runs a blank command successfully, so it
// would certify every task.
func TestBlankShellCommandIsNotAGate(t *testing.T) {
	if out := judge(t, "type = \"shell\"\ncommand = \" \\n\"", t.TempDir()); out.Verdict != symphony.GateErr {
		t.Fatalf("blank command: %+v, want a gate error", out)
	}
}

// TestShellGateLeavesNoProcesses covers what a gate command may leave behind
// however it ends, and the verdict each ending gives.
func TestShellGateLeavesNoProcesses(t *testing.T) {
	const child = `(trap '' TERM HUP; echo $$ >/dev/null; exec sleep 300) & echo $! >child; `
	for _, tc := range []struct {
		name, command string
		timeout       time.Duration
		want          symphony.GateVerdict
	}{
		{"passes", child + "exit 0", time.Minute, symphony.GateGreen},
		{"fails", child + "exit 3", time.Minute, symphony.GateRed},
		{"kills itself", child + "kill -9 $$", time.Minute, symphony.GateRed},
		{"command missing", child + "no-such-command-here", time.Minute, symphony.GateRed},
		{"times out", child + "trap '' TERM; while :; do sleep 1; done", 3 * time.Second, symphony.GateErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			formulas, workspace := t.TempDir(), t.TempDir()
			writeFormula(t, formulas, "gate", "type = \"shell\"\ncommand = "+strconv.Quote(tc.command))
			r := newTestRunner(t, formulas, newFakeHub(), newMemKV(), gate.OsExec, nil)
			r.CheckTimeout = tc.timeout
			req := gateReq(testIssue(), 1, "r1")
			req.Workspace = workspace
			out, err := r.Evaluate(t.Context(), req)
			if err != nil || out.Verdict != tc.want {
				t.Fatalf("outcome = %+v, %v; want verdict %d", out, err, tc.want)
			}
			raw, err := os.ReadFile(filepath.Join(workspace, "child")) //nolint:gosec // G304: test-owned path.
			if err != nil {
				t.Fatalf("the gate never started its child: %v", err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(20 * time.Second); proc.ProcessAlive(pid); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("process %d outlived the gate", pid)
				}
			}
		})
	}
}

// TestRunawayGateOutputIsBounded covers a gate that prints far more than any
// reader needs. The output goes into the next prompt and the run's
// checkpoint, and only its end says why the gate failed.
func TestRunawayGateOutputIsBounded(t *testing.T) {
	out := judge(t, `type = "shell"
command = "head -c 60000000 /dev/zero | tr '\\0' x; echo; echo FINAL ERROR; exit 1"`, t.TempDir())
	if out.Verdict != symphony.GateRed || !strings.HasSuffix(out.Output, "FINAL ERROR") {
		t.Fatalf("verdict %d with %d bytes, want red ending in the error", out.Verdict, len(out.Output))
	}
	if len(out.Output) > 64<<10 || !strings.Contains(out.Output[:64], "earlier bytes omitted") {
		t.Fatalf("output is %d bytes starting %q, want a bounded tail", len(out.Output), out.Output[:64])
	}
	// The process keeps only the tail while the command runs.
	raw, err := gate.OsExec(t.Context(), t.TempDir(), "sh", "-c", "head -c 60000000 /dev/zero; exit 1")
	var red *gate.ExitFailure
	if !errors.As(err, &red) || len(raw) > 64<<10 {
		t.Fatalf("OsExec kept %d bytes, %v", len(raw), err)
	}
}

// TestBdNeedsHumanStatusKeepsTheProjectsOwn starts from a tracker with its own
// custom statuses. Replacing them would make bd refuse the project's status
// changes.
func TestBdNeedsHumanStatusKeepsTheProjectsOwn(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 to run the bd integration test")
	}
	dir := t.TempDir()
	runBd(t, dir, "init")
	hub, err := gate.NewBdHub("", dir, "lambe-integration")
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.NewShellTransport("bd", dir, "lambe-integration")
	for _, tc := range []struct{ before, want string }{
		{"", "needs-human"},
		{"in_review,qa:wip", "in_review,qa:wip,needs-human"},
		{"needs-human:frozen, in_review", "needs-human:frozen, in_review"},
	} {
		if tc.before != "" {
			runBd(t, dir, "config", "set", "status.custom", tc.before)
		}
		for range 2 {
			if err := hub.EnsureNeedsHumanStatus(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := tr.ConfigGet(t.Context(), "status.custom"); err != nil || got != tc.want {
			t.Errorf("from %q: %q, %v; want %q", tc.before, got, err, tc.want)
		}
	}
	id := bdCreateIssue(t, dir, "parked")
	for _, status := range []string{"in_review", "needs-human"} {
		runBd(t, dir, "update", id, "--status", status)
	}
}
