package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestSymphonyWorkspaceOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	_, first, err := reserveSymphonyWorkspace(root, "workflow-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Release() })
	if _, _, err := reserveSymphonyWorkspace(root, "workflow-a"); !errors.Is(err, daemon.ErrLockHeld) {
		t.Fatalf("concurrent owner error = %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reserveSymphonyWorkspace(root, "workflow-b"); err == nil || !strings.Contains(err.Error(), "another workflow") {
		t.Fatalf("different owner error = %v", err)
	}
	_, again, err := reserveSymphonyWorkspace(root, "workflow-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Release() })
}

func TestSymphonyWorkspaceReservationDoesNotFollowSidecars(t *testing.T) {
	root := t.TempDir()
	sentinel := filepath.Join(t.TempDir(), "untouched")
	must(t, os.WriteFile(sentinel, []byte("unchanged"), 0o600))
	for _, name := range []string{".lambe-workspace.lock", ".lambe-workspace.lock.pid"} {
		must(t, os.Symlink(sentinel, filepath.Join(root, name)))
	}
	_, lock, err := reserveSymphonyWorkspace(root, "workflow")
	must(t, err)
	must(t, lock.Release())
	for _, name := range []string{".lambe-workspace.lock", ".lambe-workspace.lock.pid"} {
		if target, err := os.Readlink(filepath.Join(root, name)); err != nil || target != sentinel {
			t.Fatalf("%s changed: %q, %v", name, target, err)
		}
	}
	data, err := os.ReadFile(sentinel) // #nosec G304 -- test-owned fixture
	if err != nil || string(data) != "unchanged" {
		t.Fatalf("sentinel changed: %q, %v", data, err)
	}
}

func TestSymphonyWorkspaceRejectsUnsafeRootsAndMarker(t *testing.T) {
	t.Run("group writable root", func(t *testing.T) {
		root := t.TempDir()
		must(t, os.Chmod(root, 0o770)) // #nosec G302 -- this test intentionally makes a temporary directory unsafe
		if _, _, err := reserveSymphonyWorkspace(root, "workflow"); err == nil || !strings.Contains(err.Error(), "writable only by its owner") {
			t.Fatalf("shared root error = %v", err)
		}
	})
	t.Run("group writable ancestor", func(t *testing.T) {
		parent := t.TempDir()
		must(t, os.Chmod(parent, 0o770)) // #nosec G302 -- this test intentionally makes a temporary directory unsafe
		root := filepath.Join(parent, "missing")
		if _, _, err := reserveSymphonyWorkspace(root, "workflow"); err == nil || !strings.Contains(err.Error(), "workspace ancestor") {
			t.Fatalf("shared parent error = %v", err)
		}
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created a workspace under a shared parent: %v", err)
		}
	})
	t.Run("symbolic workspace root", func(t *testing.T) {
		target := t.TempDir()
		root := filepath.Join(t.TempDir(), "alias")
		must(t, os.Symlink(target, root))
		if _, _, err := reserveSymphonyWorkspace(root, "workflow"); err == nil {
			t.Fatal("reserved a symlink target")
		}
		if _, err := os.Lstat(filepath.Join(target, ".lambe-workspace-owner")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created an owner marker at the symlink target: %v", err)
		}
	})
	t.Run("symbolic owner marker", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "looks-like-owner")
		must(t, os.WriteFile(target, []byte("workflow\n"), 0o600))
		must(t, os.Symlink(target, filepath.Join(root, ".lambe-workspace-owner")))
		if _, _, err := reserveSymphonyWorkspace(root, "workflow"); err == nil || !strings.Contains(err.Error(), "open workspace owner marker") {
			t.Fatalf("symlink marker error = %v", err)
		}
	})
}

func TestSymphonyDefaultWorkspaceIsPrivateAndNotStateOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LAMBE_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	wf, err := symphony.ParseWorkflow([]byte(`---
tracker:
  kind: command
  provider:
    command: [/bin/sh, ./queue]
  active_states: [Todo]
  terminal_states: [Done]
---
Work on {{ issue.identifier }}.`), nil)
	must(t, err)
	_, root, err := symphonySettings(wf, dir)
	must(t, err)
	if want := filepath.Join(home, ".local", "state", "lambe", "symphony_workspaces"); root != want {
		t.Errorf("default root = %q, want %q", root, want)
	}
	reserved, lock, err := reserveSymphonyWorkspace(filepath.Join(root, "workflow-hash"), "workflow")
	must(t, err)
	defer func() { _ = lock.Release() }()
	info, err := os.Stat(reserved)
	must(t, err)
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("default workspace permissions = %o", got)
	}
}

func TestSymphonyWorkflowSettings(t *testing.T) {
	dir := t.TempDir()
	wf, err := symphony.ParseWorkflow([]byte(`---
tracker:
  kind: command
  provider:
    command: [/bin/sh, ./queue]
  active_states: [Todo, In Progress]
  terminal_states: [Done]
workspace:
  root: workspaces
polling:
  interval_ms: 1250
codex:
  command: 'codex app-server'
  read_timeout_ms: 250
  stall_timeout_ms: 0
---
Work on {{ issue.identifier }}.`), nil)
	if err != nil {
		t.Fatal(err)
	}
	reader, workspace, err := symphonySettings(wf, dir)
	if err != nil || reader == nil || workspace != filepath.Join(dir, "workspaces") {
		t.Fatalf("reader=%T workspace=%q err=%v", reader, workspace, err)
	}
	if wf.PollInterval.Milliseconds() != 1250 || wf.CodexReadTimeout.Milliseconds() != 250 || wf.CodexStallTimeout >= 0 {
		t.Fatalf("parsed timing options: %+v", wf)
	}
}
