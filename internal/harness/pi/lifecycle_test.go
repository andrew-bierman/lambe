package pi_test

import (
	"context"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/pi"
)

// TestStartAfterCloseSpawnsNothing pins that a closed driver refuses to start:
// the process would have no owner left to stop it.
func TestStartAfterCloseSpawnsNothing(t *testing.T) {
	t.Parallel()
	spawned := 0
	opts, _ := testEnv(t, scriptHappy, func(o *pi.Options) {
		o.Persist = func(int, string) error { spawned++; return nil }
	})
	d := pi.New(opts)
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err == nil {
		t.Error("Start succeeded on a closed driver")
	}
	if out, err := d.Run(t.Context(), "go"); err == nil || out.Kind != harness.OutcomeFailed {
		t.Errorf("Run on a closed driver = %v, %v; want failed with an error", out.Kind, err)
	}
	if spawned != 0 {
		t.Fatalf("closed driver spawned %d processes", spawned)
	}
}

// TestConcurrentFirstCallsSpawnOnce pins that calls racing to start the
// process share one instead of orphaning the loser's.
func TestConcurrentFirstCallsSpawnOnce(t *testing.T) {
	t.Parallel()
	opts, logPath := testEnv(t, scriptHappy, func(o *pi.Options) {
		o.CallTimeout = 20 * time.Second
		// Hold the first spawn open long enough for the other calls to arrive.
		o.Persist = func(int, string) error { time.Sleep(200 * time.Millisecond); return nil }
	})
	d := pi.New(opts)
	t.Cleanup(func() { _ = d.Close(context.WithoutCancel(t.Context())) })
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := d.SessionStats(t.Context()); err != nil {
				t.Errorf("session stats: %v", err)
			}
		})
	}
	wg.Wait()
	if got := strings.Count(readLog(t, logPath), "argv "); got != 1 {
		t.Fatalf("%d processes spawned, want 1", got)
	}
}

// TestPromptDuringRetryBackoffSteers pins that the agent counts as streaming
// until it settles: Pi refuses a plain prompt between agent_end and the retry.
func TestPromptDuringRetryBackoffSteers(t *testing.T) {
	t.Parallel()
	d, logPath := startedDriver(t, steps([]string{
		recStart, `{"type":"agent_end","willRetry":true}`, "sleep 1h",
	}), nil)
	if err := d.Prompt(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	for ev := range d.Events() {
		if _, ok := ev.(harness.AgentEndedEvent); ok {
			break
		}
	}
	if err := d.Prompt(t.Context(), "second"); err != nil {
		t.Fatal(err)
	}
	if log := readLog(t, logPath); !strings.Contains(log, `"type":"steer","message":"second"`) {
		t.Fatalf("prompt during retry backoff was not a steer:\n%s", log)
	}
}

// TestAnsweredProbeRestoresSilenceWindow pins that an agent which moves again
// after a probe gets the full silence window, not the probe window, for its
// next quiet spell.
func TestAnsweredProbeRestoresSilenceWindow(t *testing.T) {
	t.Parallel()
	d, _ := startedDriver(t, steps([]string{
		recStart, "await " + pi.DefaultSteerProbeMessage,
		`{"type":"turn_start"}`, "sleep 700ms", recEnd, recSettled,
	}), func(o *pi.Options) {
		o.SilenceAfter = 1500 * time.Millisecond
		o.ProbeWindow = 300 * time.Millisecond
		o.TerminateGrace = 300 * time.Millisecond
	})
	drainEvents(d)
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %v, want settled: the agent answered its probe", out.Kind)
	}
}

// TestQueuedProbeIsNotAnAnswer pins the other side: Pi acknowledges and
// queues a steer even when the agent itself is stuck.
func TestQueuedProbeIsNotAnAnswer(t *testing.T) {
	t.Parallel()
	d, logPath := startedDriver(t, steps([]string{
		recStart, "await " + pi.DefaultSteerProbeMessage, `{"type":"queue_update"}`, "sleep 1h",
	}), func(o *pi.Options) {
		o.SilenceAfter = 200 * time.Millisecond
		o.ProbeWindow = 200 * time.Millisecond
		o.TerminateGrace = 300 * time.Millisecond
	})
	drainEvents(d)
	if out := runBounded(t, d); out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome = %v, want watchdog_killed", out.Kind)
	}
	if got := strings.Count(readLog(t, logPath), pi.DefaultSteerProbeMessage); got != 1 {
		t.Fatalf("%d probes sent, want 1", got)
	}
}

// TestToolStartedBeforeRunIsNotAStall pins that a tool already running when Run
// steers into the turn counts as in flight.
func TestToolStartedBeforeRunIsNotAStall(t *testing.T) {
	t.Parallel()
	d, _ := startedDriver(t, steps([]string{
		recStart, `{"type":"tool_execution_start","toolCallId":"t1","toolName":"bash"}`,
		`await "message":"go"`, "sleep 900ms",
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"bash"}`, recEnd, recSettled,
	}), func(o *pi.Options) {
		o.SilenceAfter = 150 * time.Millisecond
		o.ProbeWindow = 150 * time.Millisecond
		o.TerminateGrace = 300 * time.Millisecond
	})
	if err := d.Prompt(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	for ev := range d.Events() {
		if _, ok := ev.(harness.ToolExecutionStartedEvent); ok {
			break
		}
	}
	drainEvents(d)
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %v, want settled", out.Kind)
	}
}

// TestStatsSurviveEventBurst pins that events queued ahead of the stats
// response do not keep the settle from reading it.
func TestStatsSurviveEventBurst(t *testing.T) {
	t.Parallel()
	d, _ := startedDriver(t, scriptStatsBurst, nil)
	drainEvents(d)
	out := runBounded(t, d)
	if out.Kind != harness.OutcomeSettled || out.Stats == nil {
		t.Fatalf("outcome = %v with stats %v, want settled with stats", out.Kind, out.Stats)
	}
}

// TestAgentThatStopsReadingIsStillKilled pins that a prompt larger than the
// stdin pipe cannot block the run or its kill ladder.
func TestAgentThatStopsReadingIsStillKilled(t *testing.T) {
	t.Parallel()
	prompt := strings.Repeat("x", 1<<20)
	t.Run("watchdog", func(t *testing.T) {
		d, _ := startedDriver(t, scriptDeaf, func(o *pi.Options) {
			o.SilenceAfter = 150 * time.Millisecond
			o.ProbeWindow = 150 * time.Millisecond
			o.TerminateGrace = 300 * time.Millisecond
			o.CallTimeout = 20 * time.Second
		})
		done := make(chan harness.Outcome, 1)
		go func() {
			out, err := d.Run(t.Context(), prompt)
			if err != nil {
				t.Errorf("a watchdog kill is a value, not an error: %v", err)
			}
			done <- out
		}()
		select {
		case out := <-done:
			if out.Kind != harness.OutcomeWatchdogKilled {
				t.Fatalf("outcome = %v, want watchdog_killed", out.Kind)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("run blocked writing the prompt")
		}
	})
	t.Run("call timeout", func(t *testing.T) {
		d, _ := startedDriver(t, scriptDeaf, nil)
		done := make(chan error, 1)
		go func() { done <- d.Prompt(t.Context(), prompt) }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("prompt to an agent that does not read succeeded")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("prompt ignored its call timeout")
		}
	})
}

// TestOutputEOFWithoutExitEndsRun pins that an agent which closes stdout but
// keeps running is terminated instead of hanging the run.
func TestOutputEOFWithoutExitEndsRun(t *testing.T) {
	t.Parallel()
	persist := &persistCapture{}
	d, _ := startedDriver(t, steps([]string{recStart, "eof", "sleep 1h"}), func(o *pi.Options) {
		o.WaitDelay = 200 * time.Millisecond
		o.TerminateGrace = 300 * time.Millisecond
		o.Persist = persist.capture
	})
	drainEvents(d)
	done := make(chan harness.Outcome, 1)
	go func() {
		out, _ := d.Run(t.Context(), "go")
		done <- out
	}()
	select {
	case out := <-done:
		if out.Kind != harness.OutcomeProcessExited || !out.Retryable {
			t.Fatalf("outcome = %+v, want a retryable process_exited", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run hung on an agent without output")
	}
	_, pgid, _ := persist.snapshot()
	waitGroupGone(t, pgid, 5*time.Second)
}

// TestCloseDuringFloodLeaksNothing pins that Close keeps draining an agent that
// writes faster than the buffers hold, so its reader goroutines end.
func TestCloseDuringFloodLeaksNothing(t *testing.T) {
	// Serial: goleak.Find inspects process-wide goroutines.
	before := goleak.IgnoreCurrent()
	opts, _ := testEnv(t, scriptFlood, func(o *pi.Options) { o.TerminateGrace = 200 * time.Millisecond })
	d := pi.New(opts)
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a full event stream", func() bool { return len(d.Events()) == cap(d.Events()) })
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := goleak.Find(before); err != nil {
		t.Fatal(err)
	}
}

// TestCloseDuringRun pins, under the race detector, that Close may overlap a
// Run at any point.
func TestCloseDuringRun(t *testing.T) {
	t.Parallel()
	for _, delay := range []time.Duration{0, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond} {
		d, _ := startedDriver(t, scriptSilentAck, func(o *pi.Options) { o.TerminateGrace = 200 * time.Millisecond })
		done := make(chan harness.Outcome, 1)
		go func() {
			out, _ := d.Run(t.Context(), "go")
			done <- out
		}()
		time.Sleep(delay)
		if err := d.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run outlived Close")
		}
	}
}

// TestStartAfterCancelledRunReplacesTheAgent pins that a Start that follows a
// cancelled Run at once never hands back the agent whose kill ladder was only
// queued: the next turn gets a fresh process.
func TestStartAfterCancelledRunReplacesTheAgent(t *testing.T) {
	// One P keeps the queued ladder off another thread: the goroutine that
	// hands the cancelled run back is the one that calls Start, and the ladder
	// must not run between the two. Repeating the hand-off keeps one lucky
	// schedule from hiding a regression.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	d, logPath := startedDriver(t, scriptSilentAck, func(o *pi.Options) {
		o.SilenceAfter = 30 * time.Second // only the cancel path may kill
		o.TerminateGrace = 300 * time.Millisecond
	})
	base := t.Context()
	for i := range 10 {
		ctx, cancel := context.WithCancel(base)
		started := make(chan error, 1)
		go func() {
			_, _ = d.Run(ctx, "will be cancelled")
			started <- d.Start(base)
		}()
		// The cancel may land before or after the prompt is acknowledged;
		// either way the run hands back through the cancellation path.
		waitFor(t, "the prompt to reach the agent", func() bool {
			data, err := os.ReadFile(logPath) //nolint:gosec // G304: test-owned log path.
			return err == nil && strings.Count(string(data), `"type":"prompt"`) > i
		})
		cancel()
		if err := <-started; err != nil {
			t.Fatalf("start after cancelled run %d: %v", i, err)
		}
		if got, want := strings.Count(readLog(t, logPath), "argv "), i+2; got != want {
			t.Fatalf("after cancelled run %d: %d processes spawned, want %d", i, got, want)
		}
	}
}

// TestResumeRecordsStatsUnderNewSession pins the fallback session id for stats
// that name none: after Resume it is the resumed session's.
func TestResumeRecordsStatsUnderNewSession(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	d, _ := startedDriver(t, steps([]string{recStart, recEnd, recSettled}), func(o *pi.Options) {
		o.SessionID = "old"
		o.Stats = sink
	})
	drainEvents(d)
	if err := d.Resume(t.Context(), "new"); err != nil {
		t.Fatal(err)
	}
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %v, want settled", out.Kind)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.session) != 1 || sink.session[0] != "new" {
		t.Fatalf("stats recorded under %q, want the resumed session", sink.session)
	}
}
