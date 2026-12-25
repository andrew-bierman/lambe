package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// runTestDaemon starts one daemon life over tr and returns its stop function.
func runTestDaemon(t *testing.T, root, workflow string, tr tracker.Tracker, runner symphony.AgentRunner) (stop func()) {
	t.Helper()
	d, err := New(Options{
		Config:   &config.Config{Supervisor: config.Supervisor{TickSeconds: 1, HeartbeatInterval: time.Hour}},
		StateDir: filepath.Join(root, "state"), Machine: "test", WorkflowPath: workflow,
		Wire: func(a *Assembly) error {
			a.Trackers = []tracker.Tracker{tr}
			a.Runner = runner
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := waitRun(t, done); err != nil {
				t.Errorf("daemon run: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// A daemon stopped mid-turn long enough for its lease to be reclaimed must
// replay that turn when it claims the issue again, not spend a new attempt.
func TestDaemonReplaysInterruptedTurnAfterItsClaimWasReclaimed(t *testing.T) {
	root := t.TempDir()
	workflow := writeWorkflow(t, root)
	tr := newFakeTracker()
	tr.issues["work"] = tracker.Issue{ID: "work", Title: "task", Status: "ready"}

	entered := make(chan struct{})
	stop := runTestDaemon(t, root, workflow, tr, daemonTurnFunc(func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
		if err := req.RecordThread("saved-thread", "pi"); err != nil {
			return symphony.TurnResult{Exit: symphony.TurnFailure}, err
		}
		close(entered)
		<-ctx.Done()
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}))
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("first daemon never started the turn")
	}
	stop()

	tr.mu.Lock()
	issue := tr.issues["work"]
	issue.Assignee, issue.Status = "", "ready"
	tr.issues["work"] = issue
	tr.mu.Unlock()

	resumed := make(chan symphony.TurnRequest, 1)
	runTestDaemon(t, root, workflow, tr, daemonTurnFunc(func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
		select {
		case resumed <- req:
		default:
		}
		<-ctx.Done()
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}))
	select {
	case req := <-resumed:
		if req.Attempt != 1 || req.Turn != 1 || req.ThreadID != "saved-thread" {
			t.Fatalf("attempt %d turn %d thread %q, want the interrupted turn replayed", req.Attempt, req.Turn, req.ThreadID)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("second daemon never resumed the issue")
	}
}

// When another supervisor takes a running issue, the live projection must stop
// showing it as this daemon's active run.
func TestDaemonLiveViewEndsRunWhoseClaimWasLost(t *testing.T) {
	root := t.TempDir()
	workflow := writeWorkflow(t, root)
	tr := newFakeTracker()
	tr.issues["work"] = tracker.Issue{ID: "work", Title: "task", Status: "ready"}
	entered := make(chan struct{}, 1)
	runTestDaemon(t, root, workflow, tr, daemonTurnFunc(func(ctx context.Context, _ symphony.TurnRequest) (symphony.TurnResult, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}))
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("daemon never started the turn")
	}
	tr.mu.Lock()
	issue := tr.issues["work"]
	issue.Assignee = "lambe@other"
	tr.issues["work"] = issue
	tr.heartbeatErr["work"] = tracker.ErrNotOwner
	tr.mu.Unlock()

	path := LivePath(filepath.Join(root, "state"), &config.Config{})
	var phase string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if snap, _, err := ReadLive(path); err == nil && len(snap.Runs) == 1 {
			if phase = snap.Runs[0].Phase; phase == "stopped: claim lost" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("live phase = %q after the claim moved to another supervisor", phase)
}

// The PID hint belongs to whoever holds the lock; a departing instance must
// not delete its successor's.
func TestReleaseKeepsSuccessorPidHint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lambe.lock")
	var wg sync.WaitGroup
	stop := time.Now().Add(time.Second)
	for range 4 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				lock, err := AcquireStateLock(path)
				if errors.Is(err, ErrLockHeld) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				time.Sleep(200 * time.Microsecond)
				if lock.PidHint() != os.Getpid() {
					t.Error("the holder's pid hint was removed by the previous holder")
				}
				if err := lock.Release(); err != nil {
					t.Error(err)
				}
				if t.Failed() {
					return
				}
			}
		})
	}
	wg.Wait()
}

// The run marker must reach the agent process itself, and a profile override
// must not replace it.
func TestAgentProcessCarriesItsRunMarker(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "marker")
	agent := filepath.Join(dir, "agent")
	script := "#!/bin/sh\nprintf %s \"$" + proc.AgentRunEnv + "\" > '" + out + "'\n"
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil { // #nosec G306 -- the test executes this file
		t.Fatal(err)
	}
	r := newHarnessRunner("marked", &config.Config{
		Harness: "marked",
		HarnessProfiles: map[string]config.HarnessProfile{"marked": {
			Driver:  "pi",
			Command: []string{agent},
			Env:     []string{proc.AgentRunEnv + "=override"},
		}},
	})
	drv, err := r.newDriver(symphony.TurnRequest{SessionID: "a", Workspace: dir, AgentMark: "run-marker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The stand-in agent exits at once, so the handshake is expected to fail.
	_ = drv.Start(t.Context())
	if err := drv.Close(t.Context()); err != nil {
		t.Logf("close: %v", err)
	}
	got, err := os.ReadFile(out) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "run-marker" {
		t.Fatal("the agent did not receive its run marker")
	}
}
