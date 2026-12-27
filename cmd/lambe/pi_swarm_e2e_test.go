package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// These tests run the real lambe binary with the pi harness against
// internal/harness/pi/fakepi, which models the pi-swarm extension.

// countingGate passes only with done.txt and records each verdict, so a gate
// that ran too early leaves a "1" behind.
const countingGate = `test -f done.txt; rc=$?; echo $rc >> "$LAMBE_FAKE_DIR/gate.log"; exit $rc`

// swarmMembers is the number of child processes fakepi starts per swarm.
const swarmMembers = 3

// piSupervisor is short enough to exercise the silence watchdog and long
// enough that a loaded machine does not trip it: fakepi refreshes a live
// swarm's status every 200ms.
const piSupervisor = `  tick_seconds: 1
  silence_timeout: 3s
  probe_window: 3s
  turn_timeout: 4m
  heartbeat_interval: 30s
`

// fakeEvent mirrors fakepi's Event record.
type fakeEvent struct {
	At   int64  `json:"at"`
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Text string `json:"text"`
}

// process is one recorded process, pinned to its kernel identity so a recycled
// pid is never mistaken for it or signalled.
type process struct {
	pid      int
	identity string
}

func newPiRig(t *testing.T, env ...string) *supervisionRig {
	t.Helper()
	return newRig(t, rigOptions{harness: "pi", gate: countingGate, supervisor: piSupervisor, env: env})
}

// events returns fakepi's records with the given name, in order.
func (r *supervisionRig) events(name string) []fakeEvent {
	f, err := os.Open(filepath.Join(r.root, "fake", "events.jsonl")) // #nosec G304 -- temp dir
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []fakeEvent
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var ev fakeEvent
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Name == name {
			out = append(out, ev)
		}
	}
	return out
}

func (r *supervisionRig) waitEvents(name string, n int) []fakeEvent {
	r.t.Helper()
	r.waitFor(300*time.Second, 50*time.Millisecond, fmt.Sprintf("%d %s events", n, name), func() bool { return len(r.events(name)) >= n })
	return r.events(name)
}

// release lets fakepi's held work finish.
func (r *supervisionRig) release() {
	r.t.Helper()
	r.write(filepath.Join(r.root, "fake", "release"), "")
}

// gateVerdicts returns the exit status of every gate run so far.
func (r *supervisionRig) gateVerdicts() []string {
	b, _ := os.ReadFile(filepath.Join(r.root, "fake", "gate.log")) // #nosec G304 -- temp dir
	return strings.Fields(string(b))
}

// liveSwarm waits until the first swarm has settled with every member running
// and returns Pi and its members.
func (r *supervisionRig) liveSwarm() (pi process, members []process) {
	r.t.Helper()
	settled := r.waitEvents("settled-live", 1)
	pi = r.capture(settled[0].PID)
	for _, ev := range r.waitEvents("member-start", swarmMembers) {
		members = append(members, r.capture(ev.PID))
	}
	return pi, members
}

// capture pins a running process and kills it at the end of the test if it is
// still there.
func (r *supervisionRig) capture(pid int) process {
	r.t.Helper()
	identity, err := proc.ProcessIdentity(pid)
	if err != nil {
		r.t.Fatalf("process %d is not running: %v", pid, err)
	}
	p := process{pid: pid, identity: identity}
	r.t.Cleanup(func() {
		if p.running() {
			_ = proc.KillProcess(p.pid, syscall.SIGKILL)
		}
	})
	return p
}

// running reports whether the process still executes; a zombie waiting to be
// reaped does not.
func (p process) running() bool {
	if identity, err := proc.ProcessIdentity(p.pid); err != nil || identity != p.identity {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(p.pid) + "/stat")
	if err != nil {
		return pidAlive(p.pid) // no procfs
	}
	_, rest, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func survivors(ps []process) (pids []int) {
	for _, p := range ps {
		if p.running() {
			pids = append(pids, p.pid)
		}
	}
	return pids
}

// pi-swarm asks "Start swarm ...?" from inside its tool call and the dialog has
// no timeout. Nobody is there to answer, so the driver must cancel it.
func TestE2EPiSwarmDialogIsCancelledAndRunCompletes(t *testing.T) {
	t.Parallel()
	rig := newPiRig(t, "LAMBE_FAKE_PI=dialog")
	cmd := rig.start("only")
	answers := rig.waitEvents("dialog-answer", 1)
	var got map[string]any
	if err := json.Unmarshal([]byte(answers[0].Text), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["type"] != "extension_ui_response" || got["id"] != "dialog-1" || got["cancelled"] != true {
		t.Fatalf("dialog answer = %s, want only type, id and cancelled:true", answers[0].Text)
	}
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, cmd)
	if prompts, answers := rig.events("prompt"), rig.events("dialog-answer"); len(prompts) != 1 || len(answers) != 1 {
		t.Fatalf("got %d prompts and %d dialog answers, want one of each", len(prompts), len(answers))
	}
}

// The coordinator settles while members are still working. The outcome, and so
// the gate, must wait for the swarm to end.
func TestE2EPiSwarmHoldsOutcomeUntilSwarmEnds(t *testing.T) {
	for _, end := range []string{"done", "clear"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			rig := newPiRig(t, "LAMBE_FAKE_PI=swarm", "LAMBE_FAKE_SWARM_END="+end)
			cmd := rig.start("only")
			_, members := rig.liveSwarm()
			// The second settle ends a turn that a member's post started.
			rig.waitEvents("settled-live", 2)
			// Watch for two silence windows: nothing may happen while held.
			for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				if v := rig.gateVerdicts(); len(v) != 0 {
					t.Fatalf("gate ran while the swarm was live: %v\n%s", v, rig.logText())
				}
				if left := survivors(members); len(left) != swarmMembers {
					t.Fatalf("only members %v survive in a live swarm\n%s", left, rig.logText())
				}
			}
			rig.release()
			rig.waitClosed(300 * time.Second)
			stopDaemon(t, cmd)
			if n := len(rig.events("prompt")); n != 1 {
				t.Fatalf("got %d prompts, want 1\n%s", n, rig.logText())
			}
			if v := rig.gateVerdicts(); len(v) != 1 || v[0] != "0" {
				t.Fatalf("gate verdicts = %v, want one pass", v)
			}
			if done, term := len(rig.events("member-done")), len(rig.events("member-term")); done != swarmMembers || term != 0 {
				t.Fatalf("%d members finished and %d were signalled, want %d and 0", done, term, swarmMembers)
			}
			if attempts, err := rig.local.Attempts(t.Context(), rig.issueID); err != nil || len(attempts) != 1 {
				t.Fatalf("attempts = %+v, err=%v; want exactly one", attempts, err)
			}
		})
	}
}

// However a daemon life ends mid-swarm, no member outlives it into the next
// prompt, including the one that ignores SIGTERM, and the next life finishes
// the work.
func TestE2EPiSwarmDaemonStopLeavesNoMembers(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		stop func(t *testing.T, daemon func(syscall.Signal), pi process)
		// clean means the members must be gone before the next life starts.
		clean     bool
		linuxOnly bool
	}{
		{name: "SIGTERM", clean: true, stop: func(_ *testing.T, daemon func(syscall.Signal), _ process) {
			daemon(syscall.SIGTERM)
		}},
		// Pi outlives its daemon here, so the next life has to stop the group.
		{name: "SIGKILL", env: []string{"LAMBE_FAKE_SURVIVE=1"}, stop: func(t *testing.T, daemon func(syscall.Signal), pi process) {
			t.Helper()
			daemon(syscall.SIGKILL)
			if !pi.running() {
				t.Fatal("Pi died with the daemon; orphan recovery is untested")
			}
		}},
		// The group leader is gone too: only its members are left.
		{name: "SIGKILL with Pi", linuxOnly: true, env: []string{"LAMBE_FAKE_SURVIVE=1"}, stop: func(_ *testing.T, daemon func(syscall.Signal), pi process) {
			daemon(syscall.SIGKILL)
			_ = proc.KillProcess(pi.pid, syscall.SIGKILL)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.linuxOnly && runtime.GOOS != "linux" {
				t.Skip("a group without its leader can only be verified through /proc; elsewhere the claim stays blocked")
			}
			t.Parallel()
			rig := newPiRig(t, append(tc.env, "LAMBE_FAKE_PI=swarm")...)
			first := rig.start("first")
			pi, members := rig.liveSwarm()
			tc.stop(t, func(sig syscall.Signal) {
				if sig == syscall.SIGTERM {
					stopDaemon(t, first)
					return
				}
				_ = first.Process.Kill()
				_ = first.Wait()
			}, pi)
			if left := survivors(append(members, pi)); tc.clean && len(left) != 0 {
				t.Fatalf("processes %v outlived a graceful stop\n%s", left, rig.logText())
			} else if !tc.clean && len(left) == 0 {
				t.Fatal("nothing outlived the daemon; orphan recovery is untested")
			}
			second := rig.start("second")
			rig.waitEvents("prompt", 2)
			if left := survivors(append(members, pi)); len(left) != 0 {
				t.Fatalf("prompted again while %v were still running\n%s", left, rig.logText())
			}
			rig.release()
			rig.waitClosed(300 * time.Second)
			stopDaemon(t, second)
			if n := len(rig.events("prompt")); n != 2 {
				t.Fatalf("got %d prompts, want one per daemon life", n)
			}
			if v := rig.gateVerdicts(); len(v) != 1 || v[0] != "0" {
				t.Fatalf("gate verdicts = %v, want one pass", v)
			}
		})
	}
}

// A live status is not a licence to hang: a swarm that stops reporting is
// killed with its members, and the task is retried.
func TestE2EPiSilentSwarmIsKilledAndRetried(t *testing.T) {
	t.Parallel()
	rig := newPiRig(t, "LAMBE_FAKE_PI=swarm", "LAMBE_FAKE_SILENT_FIRST=1")
	cmd := rig.start("only")
	pi, members := rig.liveSwarm()
	rig.waitEvents("prompt", 2)
	if left := survivors(append(members, pi)); len(left) != 0 {
		t.Fatalf("retried while %v from the silent swarm were still running\n%s", left, rig.logText())
	}
	if v := rig.gateVerdicts(); len(v) != 0 {
		t.Fatalf("a killed swarm reached the gate: %v", v)
	}
	rig.release()
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, cmd)
	if n := len(rig.events("prompt")); n != 2 {
		t.Fatalf("got %d prompts, want the silent one and its retry", n)
	}
	if attempts, err := rig.local.Attempts(t.Context(), rig.issueID); err != nil || len(attempts) != 2 {
		t.Fatalf("attempts = %+v, err=%v; want the killed one and its retry", attempts, err)
	}
}
