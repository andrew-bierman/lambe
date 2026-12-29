package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestCommandTrackerWiringWithoutBeads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.Symlink("/bin/sh", filepath.Join(dir, "sh")); err != nil {
		t.Fatal(err)
	}
	primary := config.Tracker{Name: "test", Type: "command", Path: dir, Command: []string{"./adapter"}}
	if err := os.MkdirAll(primary.FormulasDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary.FormulasDir(), "verify.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
IFS= read -r request
case "$request" in
*"capabilities"*) result='{}' ;;
*"list_attempts"*) result='[{"SessionID":"session-1","Number":3}]' ;;
*"attempts"*) result='[{"SessionID":"session-1","Number":3}]' ;;
*"put_attempt"*"session-1"*"Number\":3"*"ProcessIdentity"*)
  printf '%s' "$request" > attempt || exit 1
  result='{}' ;;
*"claim"*) result='{"ID":"work-1","Assignee":"lambe@test","Status":"in_progress"}' ;;
*"close"*"\"if_assignee\":\"lambe@test\""*)
  printf '%s' "$request" > closed || exit 1
  result='{}' ;;
*"tombstone"*|*"put_metadata"*) result='{}' ;;
*) exit 1 ;;
esac
printf '{"version":1,"result":%s}\n' "$result"
`
	if err := os.WriteFile(filepath.Join(dir, "adapter"), []byte(script), 0o700); err != nil { // #nosec G306 -- private, directly invoked test fixture
		t.Fatal(err)
	}
	cfg := &config.Config{Trackers: []config.Tracker{primary}}
	const actor = "lambe@test"
	d, err := New(Options{Config: cfg, Actor: actor, Machine: "test", StateDir: t.TempDir(), Wire: DefaultWire(cfg, "", actor)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.cancel)
	stores, err := d.trackers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	issue, err := stores[0].Claim(t.Context(), "work-1")
	if err != nil {
		t.Fatal(err)
	}
	runner := d.asm.Runner.(*harnessRunner)
	if err := runner.persist("session-1", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	groups, err := readAttempts(t.Context(), stores[0])
	if attempts := groups["session-1"]; err != nil || len(attempts) != 1 || attempts[0].Number != 3 {
		t.Fatalf("read attempts returned %+v, %v", groups, err)
	}
	outcome, err := d.asm.Gates.Evaluate(t.Context(), symphony.GateRequest{Issue: issue, Workspace: dir, Attempt: 3})
	if err != nil || outcome.Verdict != symphony.GateGreen {
		t.Fatalf("gate returned %+v, %v", outcome, err)
	}
	for _, file := range []string{"attempt", "closed"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Errorf("adapter did not record %s: %v", file, err)
		}
	}
}

func TestCommandTrackerStateNamespace(t *testing.T) {
	a := config.Tracker{Name: "test", Type: "command", Path: ".", Command: []string{"adapter", "one"}}
	b := config.Tracker{Name: "test", Type: "command", Path: ".", Command: []string{"adapter", "two"}}
	beads := config.Tracker{Name: "test", Type: "repo", Path: "."}
	instances := make(map[string]bool)
	for _, tr := range []config.Tracker{a, b, beads} {
		lock := InstanceLockName(&config.Config{Trackers: []config.Tracker{tr}})
		if instances[lock] {
			t.Errorf("lock %s reused for a different task store", lock)
		}
		instances[lock] = true
	}
	if sameTrackerConfig([]config.Tracker{a}, []config.Tracker{b}) {
		t.Fatal("changing the command should require a daemon restart")
	}
	watched := a
	watched.Watch = []string{"tasks.db"}
	if sameTrackerConfig([]config.Tracker{a}, []config.Tracker{watched}) {
		t.Fatal("changing the watched files should require a daemon restart")
	}
	if InstanceLockName(&config.Config{Trackers: []config.Tracker{a}}) != InstanceLockName(&config.Config{Trackers: []config.Tracker{watched}}) {
		t.Fatal("watched files must not change the identity of the store")
	}
}
