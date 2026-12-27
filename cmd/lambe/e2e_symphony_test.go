package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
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

// A before_run hook outlives a daemon that is killed. The next daemon stops it
// before it runs anything else in that workspace.
func TestE2ESymphonyHookOfKilledDaemonIsStopped(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("verifying another process's marker needs /proc")
	}
	t.Parallel()
	dir := t.TempDir()
	pidFile, overlap := filepath.Join(dir, "pid"), filepath.Join(dir, "overlap")
	hook := fmt.Sprintf("if test -e %[1]s; then kill -0 $(cat %[1]s) 2>/dev/null && touch %[2]s; exit 0; fi; echo $$ >%[1]s.tmp && mv %[1]s.tmp %[1]s; exec sleep 600", pidFile, overlap)
	rig := newRig(t, rigOptions{
		gate:     "test -f done.txt",
		workflow: "---\nhooks:\n  timeout_ms: 600000\n  before_run: " + strconv.Quote(hook) + "\n---\nWork {{ issue }}",
	})
	first := rig.start("first")
	var pid int
	rig.waitFor(300*time.Second, 50*time.Millisecond, "the hook to start", func() bool {
		data, _ := os.ReadFile(pidFile) // #nosec G304 -- temp dir
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 1
	})
	t.Cleanup(func() { _ = proc.Kill(pid, syscall.SIGKILL) })
	_ = first.Process.Kill()
	_ = first.Wait()
	if !pidAlive(pid) {
		t.Fatal("the hook died with its daemon; nothing to test")
	}
	second := rig.start("second")
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, second)
	if _, err := os.Stat(overlap); err == nil {
		t.Fatal("before_run ran again while the first daemon's hook was still running")
	}
}
