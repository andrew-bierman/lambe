package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Editing WORKFLOW.md under a running daemon: a broken edit keeps the last
// good workflow, and a valid one reaches the next claim without disturbing the
// run in flight.
func TestE2EWorkflowHotReloadMidRun(t *testing.T) {
	t.Parallel()
	rig := newRig(t, rigOptions{
		harness: "pi", gate: countingGate, supervisor: piSupervisor,
		workflow: "---\n---\nfirst {{ issue }}", env: []string{"LAMBE_FAKE_PI=solo"},
	})
	cmd := rig.start("only")
	rig.waitEvents("prompt", 1)
	edit := func(body, logged string) {
		t.Helper()
		// Replace the file in one step, so the watcher never reads half of it.
		next := filepath.Join(rig.repo, "WORKFLOW.md.next")
		rig.write(next, body)
		if err := os.Rename(next, filepath.Join(rig.repo, "WORKFLOW.md")); err != nil {
			t.Fatal(err)
		}
		rig.waitFor(60*time.Second, 100*time.Millisecond, logged, func() bool { return strings.Contains(rig.logText(), logged) })
	}
	edit("---\nhooks: 3\n---\nbroken {{ issue }}", "workflow reload rejected")
	edit("---\n---\nsecond {{ issue }}", "workflow reloaded")
	second := rig.addIssue("sup-second", "later task")
	rig.release()
	rig.waitIssuesClosed(300*time.Second, rig.issueID, second)
	stopDaemon(t, cmd)
	var prompts []string
	for _, ev := range rig.events("prompt") {
		prompts = append(prompts, ev.Text)
	}
	// The second task may start before or after the first finishes.
	if len(prompts) != 2 || !strings.HasPrefix(prompts[0], "first produce done.txt") || !strings.HasPrefix(prompts[1], "second later task") {
		t.Fatalf("prompts = %q, want the first task under the old workflow and the second under the new", prompts)
	}
}
