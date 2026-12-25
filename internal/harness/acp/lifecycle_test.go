package acp_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// TestCloseDuringStartLeavesNoAgent pins that a Close that lands while the
// new process is still being recorded does not orphan that process.
func TestCloseDuringStartLeavesNoAgent(t *testing.T) {
	spawned, release := make(chan int, 1), make(chan struct{})
	drv, _ := newDriver(t, "work", func(o *acp.Options) {
		o.TerminateGrace = 200 * time.Millisecond
		o.Persist = func(pgid int, _ string) error {
			spawned <- pgid
			<-release
			return nil
		}
	})
	started := make(chan error, 1)
	go func() { started <- drv.Start(t.Context()) }()
	pgid := <-spawned
	if err := drv.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-started; err == nil {
		t.Error("Start succeeded on a closed driver")
	}
	stopTestGroup(t, pgid)
}

// stopTestGroup fails when the group is still alive after a grace period, and
// removes it so a failing test leaves nothing behind.
func stopTestGroup(t *testing.T, pgid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); groupAlive(pgid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = proc.Kill(pgid, syscall.SIGKILL)
			t.Fatalf("agent process group %d leaked", pgid)
		}
	}
}

// TestConcurrentStartsSpawnOneAgent pins that callers racing to start the
// driver share one process: a second spawn would replace, and so leak, the
// first.
func TestConcurrentStartsSpawnOneAgent(t *testing.T) {
	var spawns atomic.Int32
	drv, _ := newDriver(t, "work", func(o *acp.Options) {
		o.Persist = func(int, string) error {
			spawns.Add(1)
			time.Sleep(100 * time.Millisecond)
			return nil
		}
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := drv.Start(t.Context()); err != nil {
				t.Errorf("Start: %v", err)
			}
		})
	}
	wg.Wait()
	if n := spawns.Load(); n != 1 {
		t.Fatalf("spawned %d agents, want 1", n)
	}
}

// TestAgentExitBetweenTurnsReconnects pins that an agent that exits after a
// settled turn is replaced on the same conversation for the next one.
func TestAgentExitBetweenTurnsReconnects(t *testing.T) {
	t.Run("exited", func(t *testing.T) { testReconnect(t, "resume-stop-die") })
	// Its stdout then stays open for a while after the exit.
	t.Run("exited leaving a child", func(t *testing.T) { testReconnect(t, "resume-stop-die-child") })
}

func testReconnect(t *testing.T, behavior string) {
	t.Helper()
	var spawns atomic.Int32
	var first atomic.Int32
	drv, _ := newDriver(t, behavior, func(o *acp.Options) {
		o.Persist = func(pgid int, _ string) error {
			if spawns.Add(1) == 1 {
				first.Store(int32(pgid)) //nolint:gosec // G115: pids fit in 32 bits
			}
			return nil
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if out, err := drv.Run(ctx, "one"); err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("first turn = %+v, %v", out, err)
	}
	before, _ := drv.SessionStats(ctx)
	pollUntil(t, "agent to exit", func() bool { return errors.Is(syscall.Kill(int(first.Load()), 0), syscall.ESRCH) })
	out, err := drv.Run(ctx, "two")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("turn after the agent exited = %+v, %v", out, err)
	}
	after, _ := drv.SessionStats(ctx)
	if spawns.Load() != 2 || after.SessionID != before.SessionID {
		t.Fatalf("spawns = %d, session %q then %q; want one respawn on the same session", spawns.Load(), before.SessionID, after.SessionID)
	}
}

// TestStatuslessUpdateDoesNotReviveFinishedTool pins that an update without a
// status leaves the tool call's state alone, so a hung agent with nothing
// running is still a stall.
func TestStatuslessUpdateDoesNotReviveFinishedTool(t *testing.T) {
	drv, _ := newDriver(t, "late-tool-update", func(o *acp.Options) { o.SilenceAfter = 300 * time.Millisecond })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, _ := drv.Run(ctx, "hang after the tool")
	if out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome = %+v, want watchdog_killed", out)
	}
}

// TestToolCallWithoutStatusIsRunning pins the protocol default: a tool call
// announced without a status is pending, so its silence is not a stall.
func TestToolCallWithoutStatusIsRunning(t *testing.T) {
	drv, _ := newDriver(t, "quiet-tool-no-status", func(o *acp.Options) {
		o.SilenceAfter = 300 * time.Millisecond
		o.MaxRun = 10 * time.Second
	})
	out, err := drv.Run(t.Context(), "build")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %+v, %v, want settled", out, err)
	}
}
