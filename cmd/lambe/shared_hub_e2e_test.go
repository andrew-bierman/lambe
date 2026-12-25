package main

import (
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/testdolt"
)

// These tests run two real daemons, as two machines, in the topology
// docs/MULTI-MACHINE.md supports: each host has its own checkout, and all of
// them are clients of one Dolt server.

const hubWorkflow = "---\nagent:\n  max_concurrent_agents: 1\n---\nWork {{ issue }}"

// hub is two daemons' worth of deployment on one tracker.
type hub struct {
	srv    *testdolt.Server
	a, b   *supervisionRig
	titles []string
	ids    []string
}

func newHub(t *testing.T, tasks int) *hub {
	t.Helper()
	requireHermetic(t, t.TempDir()) // testdolt runs bd below the same root
	h := &hub{srv: testdolt.Start(t)}
	host := func(name string) *supervisionRig {
		return newRig(t, rigOptions{
			harness: "pi", gate: countingGate, workflow: hubWorkflow, machine: name,
			repo: h.srv.Workspace(t, name), env: []string{"LAMBE_FAKE_PI=solo"},
			supervisor: piSupervisor + "  auto_reclaim: true\n  reclaim_grace: 5s\n",
		})
	}
	h.a, h.b = host("host-a"), host("host-b")
	for range tasks {
		h.add()
	}
	return h
}

func (h *hub) add() {
	title := fmt.Sprintf("task-%d", len(h.titles))
	h.titles = append(h.titles, title)
	h.ids = append(h.ids, h.a.addIssue(title, title))
}

// ran lists the task titles a host prompted for, in order.
func (h *hub) ran(r *supervisionRig) (titles []string) {
	for _, ev := range r.events("prompt") {
		titles = append(titles, strings.TrimSpace(strings.TrimPrefix(ev.Text, "Work ")))
	}
	return titles
}

// Two daemons share a queue: both take work, and every task runs exactly once.
func TestE2ESharedHubRunsEachTaskOnce(t *testing.T) {
	t.Parallel()
	h := newHub(t, 5)
	a, b := h.a.start("a"), h.b.start("b")
	// Work is held, so each host sits on one task until both have one.
	h.a.waitEvents("prompt", 1)
	h.b.waitEvents("prompt", 1)
	h.a.release()
	h.b.release()
	h.a.waitIssuesClosed(300*time.Second, h.ids...)
	stopDaemon(t, a)
	stopDaemon(t, b)
	all := append(h.ran(h.a), h.ran(h.b)...)
	slices.Sort(all)
	if !slices.Equal(all, h.titles) {
		t.Fatalf("tasks run: host-a %v, host-b %v; want each of %v once", h.ran(h.a), h.ran(h.b), h.titles)
	}
}

// A host dies holding a task. Once its lease expires the other host takes the
// task over, and the dead host does not repeat it when it comes back.
func TestE2ESharedHubRecoversTaskOfKilledDaemon(t *testing.T) {
	t.Parallel()
	h := newHub(t, 3)
	a, b := h.a.start("a"), h.b.start("b")
	h.a.waitEvents("prompt", 1)
	h.b.waitEvents("prompt", 1)
	lost := h.ran(h.a)[0]
	agent := h.a.capture(h.a.events("prompt")[0].PID)
	_ = a.Process.Signal(syscall.SIGKILL)
	_ = a.Wait()
	h.a.waitFor(60*time.Second, 50*time.Millisecond, "the dead host's agent to exit", func() bool { return !agent.running() })

	// bd's lease TTL is fixed at five minutes; age the lease instead.
	h.srv.ExpireLease(t, h.b.repo, h.ids[slices.Index(h.titles, lost)])
	h.b.release()
	h.b.waitIssuesClosed(300*time.Second, h.ids...)
	stopDaemon(t, b)
	got := h.ran(h.b)
	slices.Sort(got)
	if !slices.Equal(got, h.titles) {
		t.Fatalf("host-b ran %v, want each of %v once, including the lost %s", got, h.titles, lost)
	}

	// Only host-a is up now, so a new task proves it is past recovery.
	h.add()
	h.a.release()
	a = h.a.start("a-again")
	h.a.waitIssuesClosed(300*time.Second, h.ids...)
	stopDaemon(t, a)
	if got, want := h.ran(h.a), []string{lost, h.titles[3]}; !slices.Equal(got, want) {
		t.Fatalf("host-a ran %v over both lives, want %v", got, want)
	}
}
