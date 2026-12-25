package gate_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// TestGhCLIJudgesCommitByAllItsRuns pins the commit form of a gh:run gate:
// gh run view accepts only run ids, so a SHA is read through gh run list.
func TestGhCLIJudgesCommitByAllItsRuns(t *testing.T) {
	run := func(status, conclusion string) string {
		return fmt.Sprintf(`{"status":%q,"conclusion":%q}`, status, conclusion)
	}
	green, skipped := run("completed", "success"), run("completed", "skipped")
	cases := []struct {
		name string
		runs []string
		want gate.GHResult
	}{
		{name: "no runs yet pends", want: gate.GHPending},
		{name: "all green passes", runs: []string{green, green}, want: gate.GHPass},
		{name: "one failure is red", runs: []string{green, run("completed", "failure")}, want: gate.GHFail},
		{name: "one unfinished run pends", runs: []string{green, run("in_progress", "")}, want: gate.GHPending},
		{name: "skipped runs are ignored", runs: []string{skipped, green}, want: gate.GHPass},
		{name: "only skipped runs pend", runs: []string{skipped}, want: gate.GHPending},
		{name: "a full page never certifies green", runs: strings.Split(strings.Repeat(green+"|", 99)+green, "|"), want: gate.GHPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := &gate.GhCLI{Exec: func(_ context.Context, _ string, argv ...string) (string, error) {
				want := "gh run list --commit " + fullSha + " --limit 100 --json status,conclusion"
				if got := strings.Join(argv, " "); got != want {
					t.Errorf("argv = %q, want %q", got, want)
				}
				return "[" + strings.Join(tc.runs, ",") + "]", nil
			}}
			got, err := cli.CheckRun(t.Context(), fullSha)
			if err != nil || got != tc.want {
				t.Fatalf("CheckRun = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

// TestGhGateRunsInTheAttemptCheckout covers a daemon started by a service
// manager, outside any repository: gh must run where it can resolve one.
func TestGhGateRunsInTheAttemptCheckout(t *testing.T) {
	bin, checkout, other := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(checkout, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ -e .git ] || { echo 'not a git repository' >&2; exit 1; }\necho '{\"state\":\"MERGED\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake gh must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(other)
	formulas := t.TempDir()
	writeFormula(t, formulas, "pr", "type = \"gh:pr\"\npr = \"17\"")
	r := newTestRunner(t, formulas, newFakeHub(), newMemKV(), gate.OsExec, nil)

	req := gateReq(testIssue(), 1, "r1")
	req.Workspace = checkout
	if out, err := r.Evaluate(t.Context(), req); err != nil || out.Verdict != symphony.GateGreen {
		t.Fatalf("in the checkout: %+v, %v; want green", out, err)
	}
	// A workspace that is not a checkout keeps the daemon's own directory.
	if err := os.Mkdir(filepath.Join(other, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	req.Workspace = t.TempDir()
	if out, err := r.Evaluate(t.Context(), req); err != nil || out.Verdict != symphony.GateGreen {
		t.Fatalf("outside a checkout: %+v, %v; want green from the daemon directory", out, err)
	}
}

// TestGreenStandsWhenOnlyTheCloseCommentFails covers a tracker that closes
// the issue but keeps refusing its comment: the finished issue must not come
// back as a gate error and then as needs-human.
func TestGreenStandsWhenOnlyTheCloseCommentFails(t *testing.T) {
	hub, calls := newFakeBdHub(t, `if [ "$1" = comment ]; then echo "comment boom" >&2; exit 1; fi; echo '{}'`)
	formulas := t.TempDir()
	writeFormula(t, formulas, "ok", "type = \"shell\"\ncommand = \"true\"")
	r := gate.NewRunner(formulas, hub, gate.NewEscalator(newMemKV()), "me", discardLog())
	for range gate.DefaultEscalationThreshold {
		out, err := r.Evaluate(t.Context(), reqWithWorkspace(t, 1, "r1"))
		if err != nil || out.Verdict != symphony.GateGreen {
			t.Fatalf("outcome = %+v, %v; want green", out, err)
		}
	}
	log := strings.Join(calls(), "\n")
	if strings.Contains(log, "needs-human") || !strings.Contains(log, gate.MetaTombstone) {
		t.Fatalf("closed issue was escalated or not finalized:\n%s", log)
	}
}

// TestLargeGateOutputStillReachesTheTracker covers gate output larger than
// one command argument may be, as a failing test suite easily prints.
func TestLargeGateOutputStillReachesTheTracker(t *testing.T) {
	formulas := t.TempDir()
	writeFormula(t, formulas, "big", `type = "shell"
command = "head -c 300000 /dev/zero | tr '\\0' 'é'; printf 'a\\0b FINAL ERROR'; exit 1"`)
	for _, tc := range []struct {
		name    string
		attempt int
		want    string
	}{
		{"rejection comment", 1, "comment " + testIssue().ID + " -- lambe gate rejected attempt 1."},
		{"escalation at the cap", gate.DefaultAttemptCap, "update " + testIssue().ID + " --json --if-assignee lambe@test --if-status in_progress --status needs-human"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, calls := newFakeBdHub(t, `echo '{}'`)
			r := gate.NewRunner(formulas, hub, gate.NewEscalator(newMemKV()), "me", discardLog())
			out, err := r.Evaluate(t.Context(), reqWithWorkspace(t, tc.attempt, "r1"))
			if err != nil || out.Verdict != symphony.GateRed {
				t.Fatalf("verdict = %v, %v; want red", out.Verdict, err)
			}
			log := strings.Join(calls(), "\n")
			if !strings.Contains(log, tc.want) || !strings.Contains(log, "ab FINAL ERROR") {
				t.Fatalf("bd never received %q with the end of the output (%d bytes logged)", tc.want, len(log))
			}
		})
	}
}
