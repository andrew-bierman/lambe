package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestLiveProjectionSharesRealProgressAndOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live", "state.json")
	v := newLiveView(path, func(err error) { t.Errorf("write projection: %v", err) })
	v.registry = NewRunRegistry(nil, nil)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			id := fmt.Sprintf("issue-%d", i)
			v.progress(symphony.Progress{IssueID: id, Title: "task", Phase: "running", Attempt: 2, Turn: 3, Thread: "native"})
			v.event(id, harness.ToolExecutionStartedEvent{ToolName: "read"})
			v.event(id, harness.MessageCompletedEvent{Role: "assistant", Text: strings.Repeat("output", 1000)})
		})
	}
	wg.Wait()
	v.progress(symphony.Progress{IssueID: "issue-0", Phase: "stopped: gate green", Attempt: 2, Turn: 3})
	if err := v.save(); err != nil {
		t.Fatal(err)
	}
	snapshot, alive, err := ReadLive(path)
	if err != nil || !alive || len(snapshot.Runs) != 10 {
		t.Fatalf("invalid live snapshot: %+v alive=%t err=%v", snapshot, alive, err)
	}
	for _, r := range snapshot.Runs {
		if len(r.Tail) > maxRunTail || !strings.Contains(r.Tail, "output") {
			t.Fatalf("missing or unbounded output: %+v", r)
		}
	}
	run, ok := v.registry.Lookup("issue-0")
	if !ok || run.State != mcp.StateSettled || run.Attempt != 2 {
		t.Fatalf("API and terminal disagree: %+v", run)
	}
	v.snapshot.Identity = "different-boot"
	if err := v.save(); err != nil {
		t.Fatal(err)
	}
	if _, alive, err := ReadLive(path); err != nil || alive {
		t.Fatalf("stale daemon reported alive: %t %v", alive, err)
	}
}

func TestLiveHistoryPreservesOwnedWorkAndBoundsRegistry(t *testing.T) {
	v := newLiveView(filepath.Join(t.TempDir(), "state.json"), nil)
	v.registry = NewRunRegistry(nil, nil)
	v.registry.Register("long-running", "issues", "task", "", 0)
	v.progress(symphony.Progress{IssueID: "long-running", Phase: "running"})
	for i := range 110 {
		v.progress(symphony.Progress{IssueID: fmt.Sprintf("done-%d", i), Phase: "stopped: gate green"})
	}
	if len(v.snapshot.Runs) != 100 || len(v.registry.List()) != 100 {
		t.Fatal("terminal history grew without bound")
	}
	if r, ok := v.registry.Lookup("long-running"); !ok || r.State != mcp.StateRunning {
		t.Fatal("evicted owned long-running work")
	}
	ctl := &ControlAdapter{Registry: v.registry}
	handle, err := mcp.ParseRunHandle("long-running")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.CancelRun(t.Context(), handle); err == nil {
		t.Fatal("reported cancellation without stopping the supervisor")
	}
	if r, _ := v.registry.Lookup("long-running"); r.State != mcp.StateRunning {
		t.Fatal("unsupported cancel mutated state")
	}
}

func TestLiveDriverEventsNeverWriteTheSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	v := newLiveView(path, nil)
	v.event("issue", harness.MessageCompletedEvent{Role: "assistant", Text: "finished"})
	before, _, err := ReadLive(path)
	if err != nil || len(before.Runs) != 0 {
		t.Fatalf("driver drain performed disk writes: %+v %v", before, err)
	}
	v.start()
	v.close()
	after, _, err := ReadLive(path)
	if err != nil || len(after.Runs) != 1 || after.Runs[0].Tail != "finished\n" {
		t.Fatalf("writer lost final progress: %+v %v", after, err)
	}
}

func TestLiveHistoryKeepsAttemptsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.json")
	view := newLiveView(path, nil)
	view.progress(symphony.Progress{IssueID: "run", Phase: "retry", Attempt: 1})
	view.event("run", harness.MessageCompletedEvent{Role: "assistant", Text: "first attempt"})
	view.progress(symphony.Progress{IssueID: "run", Phase: "running", Attempt: 2})
	view.event("run", harness.MessageCompletedEvent{Role: "assistant", Text: "second attempt"})
	view.progress(symphony.Progress{IssueID: "run", Phase: "stopped: gate green", Attempt: 2})
	if err := view.save(); err != nil {
		t.Fatal(err)
	}

	newLiveView(path, nil)
	snapshot, alive, err := ReadLive(path)
	if err != nil || !alive || len(snapshot.Runs) != 0 || len(snapshot.History) != 2 {
		t.Fatalf("expected two historical attempts and no active runs: %+v, alive=%t, err=%v", snapshot, alive, err)
	}
	for i, want := range []string{"second attempt\n", "first attempt\n"} {
		if attempt := snapshot.History[i]; attempt.Attempt != 2-i || attempt.Tail != want {
			t.Fatalf("unexpected historical attempt: %+v", attempt)
		}
	}
}

// TestLiveSnapshotExposesLoopTickAndAgentActivity reproduces the "status lies
// when wedged" gap: the projection only changed on run text, so a wedged loop
// or a run whose agent emits only non-text events looked identical to a
// healthy one. TickAt is the loop heartbeat; LastActivityAt is per-run agent
// activity (any event, not just assistant text).
func TestLiveSnapshotExposesLoopTickAndAgentActivity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	v := newLiveView(path, nil)
	v.progress(symphony.Progress{IssueID: "a", Phase: "running", Attempt: 1})
	v.event("a", harness.UnknownEvent{Type: "heartbeat"})
	v.tick()
	if err := v.save(); err != nil {
		t.Fatal(err)
	}
	snap, _, err := ReadLive(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.TickAt.IsZero() {
		t.Error("snapshot has no loop heartbeat (TickAt)")
	}
	if len(snap.Runs) != 1 || snap.Runs[0].LastActivityAt.IsZero() {
		t.Errorf("run has no LastActivityAt after a non-text event: %+v", snap.Runs)
	}
}

func TestNeedsAttention(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	const after = 5 * time.Minute
	run := func(phase string, out, activity time.Duration) LiveRun {
		r := LiveRun{Progress: symphony.Progress{Phase: phase}}
		if out > 0 {
			r.LastOutputAt = now.Add(-out)
		}
		if activity > 0 {
			r.LastActivityAt = now.Add(-activity)
		}
		return r
	}
	for _, tc := range []struct {
		name  string
		run   LiveRun
		after time.Duration
		want  string
	}{
		{"retry", run("retry", 0, 0), after, "retrying"},
		{"deferred", run("deferred", 0, 0), after, "waiting to retry"},
		{"interrupted", run("interrupted", 0, 0), after, "interrupted"},
		{"gate escalation", run("stopped: gate escalation", 0, 0), after, "gate escalation"},
		{"gate red", run("stopped: gate red", 0, 0), after, "gate failed"},
		{"healthy running", run("running", 8*time.Second, 2*time.Second), after, ""},
		{"queued", run("queued", 0, 0), after, ""},
		{"gate green", run("stopped: gate green", 0, 0), after, ""},
		{"empty phase", run("", 0, 0), after, ""},
		{"stalled running", run("running", 6*time.Minute+10*time.Second, 0), after, "stalled · silent 6m"},
		{"stalled gating", run("gating", 9*time.Minute, 0), after, "stalled · silent 9m"},
		{"tool activity keeps it alive", run("running", 30*time.Minute, 10*time.Second), after, ""},
		{"retry silent is not double counted", run("retry", time.Hour, time.Hour), after, "retrying"},
		{"deferred silent keeps its own reason", run("deferred", time.Hour, 0), after, "waiting to retry"},
		{"stopped daemon (threshold 0)", run("running", time.Hour, 0), 0, ""},
		{"old snapshot without activity field", run("running", 7*time.Minute, 0), config.DefaultStallAfter, "stalled · silent 7m"},
		{"exactly at the threshold", run("running", after, 0), after, ""},
		{"just past the threshold", run("running", after+time.Second, 0), after, "stalled · silent 5m"},
		{"never produced output", run("running", 0, 0), after, ""},
		{"custom threshold", run("running", 90*time.Second, 0), time.Minute, "stalled · silent 2m"},
		{"sub-minute silence reads 1m", run("running", 31*time.Second, 0), 30 * time.Second, "stalled · silent 1m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, ok := NeedsAttention(tc.run, now, tc.after)
			if reason != tc.want || ok != (tc.want != "") {
				t.Fatalf("got %q, %v want %q", reason, ok, tc.want)
			}
		})
	}
}

// A SIGKILL between writing and renaming a snapshot leaves its temporary file.
// The next daemon life on the same snapshot removes it, and no one else's.
func TestLiveViewRemovesTemporariesOfAKilledDaemon(t *testing.T) {
	const writerEnv, name = "LAMBE_LIVE_WRITER", "lambe-a.json"
	if os.Getenv(writerEnv) != "" {
		view := newLiveView(name, nil) // in the working directory
		view.progress(symphony.Progress{IssueID: strings.Repeat("x", 4<<20), Phase: "running", Attempt: 1})
		for {
			_ = view.save()
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	temporaries := func() (names []string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != name {
				names = append(names, e.Name())
			}
		}
		return names
	}
	for deadline := time.Now().Add(time.Minute); len(temporaries()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no kill landed inside a snapshot write")
		}
		writer := exec.Command(os.Args[0], "-test.run=^TestLiveViewRemovesTemporariesOfAKilledDaemon$") // #nosec G204 G702 -- this test binary
		writer.Dir, writer.Env = dir, append(os.Environ(), writerEnv+"=1")
		if err := writer.Start(); err != nil {
			t.Fatal(err)
		}
		for len(temporaries()) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		_ = writer.Process.Kill()
		_ = writer.Wait()
	}

	// Another instance shares the directory and may be mid-write.
	other, err := os.CreateTemp(dir, ".live-lambe-b.json-*")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Close()
	newLiveView(path, func(err error) { t.Error(err) })
	if got, want := temporaries(), []string{filepath.Base(other.Name())}; !slices.Equal(got, want) {
		t.Fatalf("files beside the snapshot = %v, want %v", got, want)
	}
}

// Run history that cannot be read is replaced, but not silently.
func TestLiveViewReportsUnreadableHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.json")
	var reported []error
	report := func(err error) { reported = append(reported, err) }
	newLiveView(path, report)
	if len(reported) != 0 {
		t.Fatalf("a first start reported %v", reported)
	}
	if err := os.WriteFile(path, []byte(`{"PID":1,"Runs":[{"Iss`), 0o600); err != nil {
		t.Fatal(err)
	}
	newLiveView(path, report)
	if len(reported) != 1 {
		t.Fatalf("reported %v, want the lost history", reported)
	}
	if _, alive, err := ReadLive(path); err != nil || !alive {
		t.Fatalf("snapshot not replaced: alive=%t, err=%v", alive, err)
	}
}

func TestLiveViewEventCoalescesNotificationAndKeepsRunIndexConsistent(t *testing.T) {
	t.Parallel()
	v := newLiveView(filepath.Join(t.TempDir(), "state.json"), nil)
	v.registry = NewRunRegistry(nil, nil)
	notifications := 0
	v.changed = func() { notifications++ }

	v.event("issue-a", harness.MessageCompletedEvent{Role: "assistant", Text: "hello"})
	if notifications != 1 {
		t.Fatalf("changed notifications = %d, want 1 per event", notifications)
	}
	v.event("issue-a", harness.UnknownEvent{Type: "heartbeat"})
	if notifications != 2 {
		t.Fatalf("changed notifications after non-text event = %d, want 2", notifications)
	}

	// Fill past the 100-run cap so eviction shifts indices in v.runIndex.
	v.progress(symphony.Progress{IssueID: "active-keep", Phase: "running"})
	for i := range 110 {
		v.progress(symphony.Progress{IssueID: fmt.Sprintf("done-%d", i), Phase: "stopped: gate green"})
	}
	v.event("active-keep", harness.MessageCompletedEvent{Role: "assistant", Text: "still indexed"})
	snap := v.current()
	found := false
	for _, r := range snap.Runs {
		if r.IssueID == "active-keep" {
			found = true
			if r.Tail != "still indexed\n" {
				t.Fatalf("active-keep tail = %q, want %q", r.Tail, "still indexed\n")
			}
		}
	}
	if !found {
		t.Fatal("active-keep missing after eviction")
	}
}

func TestAppendBoundedTail(t *testing.T) {
	t.Parallel()
	// Small append.
	if got := appendBoundedTail("abc", "def", true); got != "abcdef\n" {
		t.Fatalf("small newline = %q, want %q", got, "abcdef\n")
	}
	if got := appendBoundedTail("abc", "def", false); got != "abcdef" {
		t.Fatalf("small plain = %q, want %q", got, "abcdef")
	}
	// Crossing boundary keeps exact trailing maxRunTail bytes.
	prev := strings.Repeat("a", maxRunTail-10)
	add := strings.Repeat("b", 25)
	got := appendBoundedTail(prev, add, true)
	want := strings.Repeat("a", maxRunTail-26) + add + "\n"
	if len(got) != maxRunTail || got != want {
		t.Fatalf("crossing boundary len=%d want=%d match=%v", len(got), len(want), got == want)
	}
	// Single chunk larger than maxRunTail.
	huge := strings.Repeat("x", maxRunTail+500) + "TAIL"
	gotNL := appendBoundedTail("old", huge, true)
	if len(gotNL) != maxRunTail || !strings.HasSuffix(gotNL, "TAIL\n") {
		t.Fatalf("huge newline len=%d suffix=%q", len(gotNL), gotNL[max(0, len(gotNL)-10):])
	}
	gotPlain := appendBoundedTail("old", huge, false)
	if len(gotPlain) != maxRunTail || !strings.HasSuffix(gotPlain, "TAIL") {
		t.Fatalf("huge plain len=%d suffix=%q", len(gotPlain), gotPlain[max(0, len(gotPlain)-10):])
	}
}

func TestRunRegistryFindAndEffectsQueueReset(t *testing.T) {
	t.Parallel()
	reg := NewRunRegistry(nil, nil)
	reg.Register("id-1", "issues", "p1", "", 0)
	reg.mu.Lock()
	reg.runs["id-1"].Identifier = "PROJ-7"
	reg.runs["id-1"].State = mcp.StateSettled
	reg.mu.Unlock()
	reg.Register("id-2", "issues", "p2", "", 0)
	reg.mu.Lock()
	reg.runs["id-2"].Identifier = "PROJ-7"
	reg.runs["id-2"].State = mcp.StateRunning
	reg.mu.Unlock()

	if got, ok := reg.find("id-1"); !ok || got.IssueID != "id-1" {
		t.Fatalf("find by id = %+v, %v", got, ok)
	}
	if got, ok := reg.find("PROJ-7"); !ok || got.IssueID != "id-2" {
		t.Fatalf("find by identifier preferred settled over live: %+v, %v", got, ok)
	}
	if _, ok := reg.find(""); ok {
		t.Fatal("find empty matched")
	}

	// Verify effects queue runs in order and releases its backing array once drained.
	var order []int
	done := make(chan struct{})
	const total = 10
	for i := range total {
		reg.enqueue("test", "id-2", false, func(context.Context) error {
			order = append(order, i)
			if i == total-1 {
				close(done)
			}
			return nil
		})
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("effects queue did not drain")
	}
	deadline := time.Now().Add(time.Second)
	for {
		reg.mu.Lock()
		idle := !reg.draining && reg.effects == nil && reg.effectsHead == 0
		reg.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("effects queue did not release backing slice after drain")
		}
		time.Sleep(time.Millisecond)
	}
	if len(order) != total || order[0] != 0 || order[total-1] != total-1 {
		t.Fatalf("effects order = %v", order)
	}
}
