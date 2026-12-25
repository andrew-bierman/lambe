package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// An operator blocks an issue in Beads while its agent works. The daemon must
// stop the agent and let the run go: bd refuses to unclaim blocked work, and a
// run kept for another try would hold its checkpoint and worker slot for good.
func TestE2EGateIssueBlockedMidRunIsLetGo(t *testing.T) {
	t.Parallel()
	rig := newPiRig(t, "LAMBE_FAKE_PI=solo")
	cmd := rig.start("only")
	agent := rig.capture(rig.waitEvents("prompt", 1)[0].PID)
	checkpoints := func() int {
		files, err := filepath.Glob(filepath.Join(rig.root, "state", "sessions", "*", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	if checkpoints() != 1 {
		t.Fatalf("%d checkpoints while the agent works, want 1", checkpoints())
	}
	bd := tracker.NewShellTransport("bd", rig.repo, "operator")
	if _, err := bd.Update(t.Context(), tracker.UpdateRequest{ID: rig.issueID, Status: tracker.StatusBlocked}); err != nil {
		t.Fatal(err)
	}
	rig.waitFor(180*time.Second, 200*time.Millisecond, "the blocked run to be let go", func() bool {
		return !agent.running() && checkpoints() == 0
	})
	stopDaemon(t, cmd)
	got, err := rig.local.Dispatchable(t.Context(), tracker.DispatchQuery{IDs: []string{rig.issueID}})
	if err != nil || len(got) != 1 || got[0].Status != tracker.StatusBlocked {
		t.Fatalf("issue after the run = %+v, %v, want it still blocked", got, err)
	}
}
