package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeSyncBD(t *testing.T, script string) *BdSyncer {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bd")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil { //nolint:gosec // G306: test fixture must be executable.
		t.Fatal(err)
	}
	return &BdSyncer{Bin: bin, Dir: dir}
}

// TestBdSyncerSuccessDespiteLingeringDescendant covers a sync that finished
// while, for example, an ssh connection master still holds its output.
func TestBdSyncerSuccessDespiteLingeringDescendant(t *testing.T) {
	if err := fakeSyncBD(t, "sleep 5 &\necho Push complete.\n").Push(t.Context()); err != nil {
		t.Fatalf("completed push reported as %v", err)
	}
}

// TestBdSyncerTimeoutIsClassified pins that a hung remote reads as an
// unavailable tracker, not an unknown failure.
func TestBdSyncerTimeoutIsClassified(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err := fakeSyncBD(t, "exec sleep 30\n").Pull(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || ErrorCategory(err) != CategoryUnavailable {
		t.Fatalf("hung pull = %v (category %s), want unavailable", err, ErrorCategory(err))
	}
}

// TestBdSyncRecoversFromOutageAndDivergence runs two real replicas against
// one remote: B writes offline, A publishes meanwhile, and B's next cycle
// must merge and publish both without force.
func TestBdSyncRecoversFromOutageAndDivergence(t *testing.T) {
	bin := bdBin()
	if bin == "" {
		t.Skip("bd binary not found; set LAMBE_TEST_BD=1 with bd on PATH to run")
	}
	t.Setenv("BEADS_DIR", "") // an exported hub must not capture the replicas
	t.Setenv("BEADS_DB", "")
	root := t.TempDir()
	remote := filepath.Join(root, "remote")
	run := func(replica string, args ...string) string {
		t.Helper()
		dir := filepath.Join(root, replica)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, args...) // #nosec G204 -- fixed test argv
		cmd.Dir = dir
		// Explicit, so no parent directory's tracker can be reached.
		cmd.Env = append(cmd.Environ(), "BEADS_DIR="+filepath.Join(dir, ".beads"), "BEADS_ACTOR="+replica)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: bd %s: %v: %s", replica, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	syncer := func(replica string) *BdSyncer {
		t.Helper()
		dir := filepath.Join(root, replica)
		// bd finds a store in its own directory first; insist on one.
		if _, err := os.Stat(filepath.Join(dir, ".beads", "metadata.json")); err != nil {
			t.Fatal(err)
		}
		return &BdSyncer{Bin: bin, Dir: dir}
	}
	if err := os.Mkdir(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	run("a", "init", "--non-interactive", "-p", "rep")
	run("a", "dolt", "remote", "add", "origin", "file://"+remote)
	a := syncer("a")
	if err := a.Push(t.Context()); err != nil {
		t.Fatal(err)
	}
	run("b", "init", "--non-interactive", "-p", "rep", "--remote", "file://"+remote)
	b := syncer("b")

	if err := os.Rename(remote, remote+"-away"); err != nil {
		t.Fatal(err)
	}
	run("b", "create", "--title", "offline", "--id", "rep-b")
	if err := SyncCycle(t.Context(), b); err == nil || errors.Is(err, ErrNonFastForward) {
		t.Fatalf("sync without a remote = %v, want an outage error", err)
	}
	if err := os.Rename(remote+"-away", remote); err != nil {
		t.Fatal(err)
	}
	run("a", "create", "--title", "meanwhile", "--id", "rep-a")
	if err := SyncCycle(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := b.Push(t.Context()); !errors.Is(err, ErrNonFastForward) {
		t.Fatalf("diverged push = %v, want ErrNonFastForward", err)
	}
	if err := PushAfterWrites(t.Context(), b); err != nil {
		t.Fatalf("push after reconnect: %v", err)
	}
	if err := a.Pull(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, replica := range []string{"a", "b"} {
		out := run(replica, "list", "--json")
		if !strings.Contains(out, "rep-a") || !strings.Contains(out, "rep-b") {
			t.Fatalf("replica %s is missing a write: %s", replica, out)
		}
	}
}
