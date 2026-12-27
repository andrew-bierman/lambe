package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/worker/sshtest"
)

func TestMain(m *testing.M) {
	sshtest.Main()
	os.Exit(m.Run())
}

// recordingGate passes when the agent's file is there and records where it ran.
const recordingGate = `test -f done.txt && pwd >>"$LAMBE_FAKE_DIR/gates"`

// addWorkerHost gives the rig one worker host, reached through a fake ssh, on
// which the agent's quiet tool takes quiet, and labels the rig's issue.
func (r *supervisionRig) addWorkerHost(label, worker, quiet string) (workspaces string) {
	r.t.Helper()
	workspaces = filepath.Join(r.root, "box-ws")
	f, err := os.OpenFile(r.cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(`hosts:
  - name: box
    transport: ssh
    worker: true
    capabilities: [gpu]
    workspace_root: ` + workspaces + `
    env: ["LAMBE_FAKE_DIR=` + filepath.Join(r.root, "fake") + `", "LAMBE_FAKE_QUIET=` + quiet + `"]
worker: {probe_interval: 1s, probe_timeout: 5s, ` + worker + `}
`); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("bd", "label", "add", r.issueID, label) // #nosec G204 -- fixed test arguments
	cmd.Dir, cmd.Env = r.repo, r.env
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("bd label add: %v: %s", err, out)
	}
	return workspaces
}

// gateDirs lists the workspaces in which the gate passed.
func (r *supervisionRig) gateDirs() []string {
	data, _ := os.ReadFile(filepath.Join(r.root, "fake", "gates")) // #nosec G304 -- temp dir
	return strings.Fields(string(data))
}

// An issue that needs a capability only the worker host has runs there, from
// workspace to gate, and leaves nothing behind.
func TestE2ERunsOnWorkerHost(t *testing.T) {
	sshtest.Install(t, "")
	rig := newSupervisionRig(t, recordingGate)
	workspaces := rig.addWorkerHost("lambe/requires:gpu", "local: true", "0s")
	daemonCmd := rig.start("only")
	rig.waitClosed(300 * time.Second)
	// Stopping at once is deliberate: shutdown either finishes the cleanup on
	// the host or leaves the next daemon a checkpoint to do it from.
	stopDaemon(t, daemonCmd)
	if dirs := rig.gateDirs(); len(dirs) != 1 || filepath.Dir(dirs[0]) != workspaces {
		t.Fatalf("gate ran in %v, want one run below %s\n%s", dirs, workspaces, rig.logText())
	}
	if pids, _ := rig.spawns(); len(pids) != 1 || pidAlive(pids[0]) {
		t.Fatalf("agents %v: want exactly one, stopped", pids)
	}
	leftovers := func() []string {
		left, _ := filepath.Glob(filepath.Join(workspaces, "[^.]*"))
		return left
	}
	if len(leftovers()) != 0 {
		t.Logf("shutdown interrupted the run's completion; restarting\n%s", rig.logText())
		daemonCmd = rig.start("again")
		rig.waitFor(60*time.Second, 100*time.Millisecond, "workspace cleanup after a restart", func() bool { return len(leftovers()) == 0 })
		stopDaemon(t, daemonCmd)
	}
}

// A run whose host goes away mid-turn starts again on this machine once the
// grace period ends.
func TestE2EFailsOverWhenWorkerHostIsLost(t *testing.T) {
	srv := sshtest.Install(t, "")
	rig := newSupervisionRig(t, recordingGate, "LAMBE_FAKE_QUIET=0s")
	workspaces := rig.addWorkerHost("lambe/prefers:box", "offline_grace: 2s", "5m")
	daemonCmd := rig.start("only")
	rig.waitSpawns(1, 300*time.Second)
	if len(rig.gateDirs()) != 0 {
		t.Fatal("the run finished before the outage")
	}

	srv.SetDown(t, true)
	for _, client := range srv.Clients(t) {
		if strings.Contains(strings.Join(client.Argv, " "), "launch") {
			_ = proc.KillProcess(client.PID, syscall.SIGTERM)
		}
	}
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, daemonCmd)
	dirs := rig.gateDirs()
	if len(dirs) != 1 || filepath.Dir(dirs[0]) != filepath.Join(rig.root, "ws") {
		t.Fatalf("gate ran in %v, want one local run (worker workspaces: %s)\n%s", dirs, workspaces, rig.logText())
	}
	attempts, err := rig.local.Attempts(t.Context(), rig.issueID)
	if err != nil || len(attempts) < 2 {
		t.Fatalf("moving started work must be a new attempt: %+v err=%v", attempts, err)
	}
}

func TestDoctorChecksWorkerHosts(t *testing.T) {
	srv := sshtest.Install(t, "")
	f := newDoctorFixture(t, "hosts:\n  - {name: box, transport: ssh, worker: true, env: [\"PATH=/usr/bin:/bin\"]}\n")
	check := func(want string) checkResult {
		t.Helper()
		rs := checkWorkerHosts(t.Context(), f.cfg)
		if len(rs) != 1 || rs[0].Name != "host box" || rs[0].Status != want {
			t.Fatalf("results = %+v, want one with status %s", rs, want)
		}
		return rs[0]
	}
	check(statusOK)
	f.cfg.ACP.Command = []string{"lambe-no-such-agent"}
	if r := check(statusFail); !strings.Contains(r.Detail, "lambe-no-such-agent") {
		t.Fatalf("detail %q does not name the missing agent", r.Detail)
	}
	srv.SetDown(t, true)
	check(statusWarn)
}
