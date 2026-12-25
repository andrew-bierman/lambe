package symphony

import (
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
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestHookOfKilledDaemonIsStopped kills the process that runs a workspace
// hook, which leaves the hook running, and hands the workspace to a new loop.
func TestHookOfKilledDaemonIsStopped(t *testing.T) {
	const childEnv = "LAMBE_TEST_STALE_HOOK_CHILD"
	if os.Getenv(childEnv) != "" { // the child runs in the workspace root
		m := NewWorkspaceManager(".", nil)
		ws, err := m.Ensure(t.Context(), "i-1", nil)
		if err != nil {
			t.Fatal(err)
		}
		// The background child must be stopped along with the hook's shell.
		err = m.RunBeforeRun(t.Context(), ws.Dir, map[HookName]string{
			HookBeforeRun: "sleep 300 & echo $$ >pid.tmp && mv pid.tmp pid; wait",
		})
		t.Fatalf("hook was not interrupted: %v", err)
	}
	if runtime.GOOS != "linux" {
		t.Skip("verifying another process's marker needs /proc")
	}
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "workspace reused", true: "workspace removed"}[closed], func(t *testing.T) {
			f := newFixture(t, "work {{ issue }}")
			child := exec.Command(os.Args[0], "-test.run=^TestHookOfKilledDaemonIsStopped$") //nolint:gosec // G204: this test binary
			if err := os.MkdirAll(f.spaces.Root, 0o700); err != nil {
				t.Fatal(err)
			}
			child.Dir = f.spaces.Root
			child.Env = append(os.Environ(), childEnv+"=1")
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
			var data []byte
			for deadline := time.Now().Add(30 * time.Second); len(data) == 0; time.Sleep(10 * time.Millisecond) {
				data, _ = os.ReadFile(filepath.Join(f.spaces.Root, "i-1", "pid")) //nolint:gosec // G304: test file
				if time.Now().After(deadline) {
					t.Fatal("hook did not start")
				}
			}
			pgid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pgid <= 1 {
				t.Fatalf("hook pid %q: %v", data, err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
			_ = child.Process.Kill()
			_ = child.Wait()
			if !proc.GroupAlive(pgid) {
				t.Fatal("the hook died with its daemon; nothing to test")
			}

			issue := f.tr.issues["i-1"]
			if closed {
				issue.Status = tracker.StatusClosed
				f.loop.terminal(t.Context(), &session{issue: issue, wf: f.loader.Current(), key: "i-1"}, "closed externally")
			} else {
				f.runner.script = []func(TurnRequest) TurnResult{func(req TurnRequest) TurnResult {
					if proc.GroupAlive(pgid) {
						t.Error("agent started while the old hook was still running")
					}
					return continueTurn(req)
				}}
				if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				if f.runner.count() != 1 {
					t.Fatal("agent did not run")
				}
			}
			for deadline := time.Now().Add(10 * time.Second); proc.GroupAlive(pgid); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the old hook is still running")
				}
			}
		})
	}
}
