package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// daemonExit waits for cmd and returns its exit code, or -1 for a signal.
func daemonExit(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		return cmd.ProcessState.ExitCode()
	case <-time.After(90 * time.Second):
		t.Fatal("daemon did not exit")
		return 0
	}
}

// `systemctl stop` during startup must not leave the unit failed.
func TestE2EDaemonStoppedWhileOpeningTrackerExitsZero(t *testing.T) {
	t.Parallel()
	r := newSupervisionRig(t, "true")
	bd, err := exec.LookPath("bd")
	if err != nil {
		t.Fatal(err)
	}
	shim, opening := filepath.Join(r.root, "shim"), filepath.Join(r.root, "opening")
	if err := os.Mkdir(shim, 0o700); err != nil {
		t.Fatal(err)
	}
	// `bd status` is the first call of the tracker's own open.
	script := "#!/bin/sh\nif [ \"$1\" = status ]; then : >'" + opening + "'; exec sleep 60; fi\nexec '" + bd + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "bd"), []byte(script), 0o700); err != nil { // #nosec G306 -- executable test script
		t.Fatal(err)
	}
	r.env = append(r.env, "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := r.start("stopped")
	r.waitFor(90*time.Second, 20*time.Millisecond, "the tracker open", func() bool { _, err := os.Stat(opening); return err == nil })
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := daemonExit(t, cmd); code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, r.logText())
	}
}

// Of many simultaneous starts exactly one serves the store and the others exit
// with the lock-held code. A SIGKILL of the winner frees the store.
func TestE2EDaemonSimultaneousStartsServeOnce(t *testing.T) {
	t.Parallel()
	r := newSupervisionRig(t, "test -f done.txt")
	const starts = 6
	type exited struct{ index, code int }
	exits := make(chan exited, starts)
	cmds := make([]*exec.Cmd, starts)
	for i := range cmds {
		cmd := exec.Command(lambeBin, "run", "-config", r.cfg) // #nosec G204 -- binary built by this test
		cmd.Dir, cmd.Env = r.root, r.env
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds[i] = cmd
		waited := make(chan struct{})
		go func() {
			defer close(waited)
			_ = cmd.Wait()
			exits <- exited{i, cmd.ProcessState.ExitCode()}
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-waited:
			case <-time.After(35 * time.Second):
				_ = cmd.Process.Kill()
				<-waited
			}
		})
	}
	lost := map[int]bool{}
	for range starts - 1 {
		select {
		case e := <-exits:
			if e.code != exitCodeFor(daemon.ErrLockHeld) {
				t.Fatalf("start %d exited %d, want the lock-held code", e.index, e.code)
			}
			lost[e.index] = true
		case <-time.After(3 * time.Minute):
			t.Fatalf("%d of %d starts gave up, want all but one", len(lost), starts)
		}
	}
	r.waitClosed(3 * time.Minute)
	if pids, _ := r.spawns(); len(pids) != 1 {
		t.Fatalf("agent prompts = %d, want 1", len(pids))
	}
	for i, cmd := range cmds {
		if !lost[i] {
			_ = cmd.Process.Kill()
		}
	}
	if e := <-exits; e.code != -1 {
		t.Fatalf("the serving daemon exited %d before it was killed", e.code)
	}
	next := r.start("next")
	r.waitFor(2*time.Minute, 100*time.Millisecond, "the next daemon to serve the store", func() bool {
		snaps, _ := filepath.Glob(filepath.Join(r.root, "state", "live", "lambe-*.json"))
		if len(snaps) != 1 {
			return false
		}
		snap, alive, err := daemon.ReadLive(snaps[0])
		if err != nil {
			t.Fatalf("snapshot unreadable: %v", err)
		}
		return alive && snap.PID == next.Process.Pid
	})
	stopDaemon(t, next)
}
