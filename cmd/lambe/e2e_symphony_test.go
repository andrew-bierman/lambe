package main

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// An issue deleted from the tracker during its run is dropped. bd cannot
// release the claim of an issue that no longer exists.
func TestE2ESymphonyDeletedIssueIsForgotten(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, "test -f done.txt", "LAMBE_FAKE_QUIET=60s")
	cmd := rig.start("only")
	rig.waitSpawns(1, 300*time.Second)
	saved := func() []string {
		files, _ := filepath.Glob(filepath.Join(rig.root, "state", "sessions", "*", "*.json"))
		return files
	}
	if len(saved()) != 1 {
		t.Fatalf("checkpoints during the run: %v", saved())
	}
	var out []byte
	var err error
	for range 3 { // bd gives up when the daemon holds the embedded database for too long
		del := exec.Command("bd", "delete", rig.issueID, "--force") // #nosec G204 -- fixed command on a temp tracker
		del.Dir, del.Env = rig.repo, rig.env
		if out, err = del.CombinedOutput(); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("bd delete: %v: %s", err, out)
	}
	rig.waitFor(120*time.Second, 200*time.Millisecond, "the deleted issue to be dropped", func() bool { return len(saved()) == 0 })
	stopDaemon(t, cmd)
}
