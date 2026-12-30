package acp_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
	"github.com/andrew-bierman/lambe/internal/proc"
	"go.uber.org/goleak"
)

// fakeagentBin is built once per test run by TestMain; every test drives the
// real protocol through it.
var fakeagentBin string

// leakIgnores lists goroutines that are bounded timers, not leaks:
//   - agentProc.waitOwner sleeps one proc.DefaultWaitDelay after the reap before
//     closing the stdout read end (it never blocks in Cmd.Wait here; that frame
//     would not match this top function);
//   - proc.TerminateGroup waits out TerminateGrace on a fire-and-forget kill.
var leakIgnores = []goleak.Option{
	goleak.IgnoreTopFunction("github.com/andrew-bierman/lambe/internal/harness/acp.(*agentProc).waitOwner"),
	goleak.IgnoreTopFunction("github.com/andrew-bierman/lambe/internal/proc.TerminateGroup"),
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lambe-acp-fakeagent")
	if err != nil {
		panic(err)
	}
	bin := filepath.Join(dir, "fakeagent")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/andrew-bierman/lambe/internal/harness/acp/fakeagent").CombinedOutput() //nolint:gosec // G204: builds the in-tree test double at a fixed repo-relative path.
	if err != nil {
		panic(string(out))
	}
	fakeagentBin = bin
	code := m.Run()
	_ = os.RemoveAll(dir)
	// Not goleak.VerifyTestMain: it exits the process, which would skip the
	// temp-dir cleanup above.
	if code == 0 {
		if err := goleak.Find(leakIgnores...); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

// newDriver builds a driver over the fake agent with the given behavior.
func newDriver(t *testing.T, behavior string, mutate func(*acp.Options)) (*acp.Driver, <-chan harness.Event) {
	t.Helper()
	opts := acp.Options{
		Argv:         []string{fakeagentBin, behavior},
		CallTimeout:  5 * time.Second,
		SilenceAfter: 2 * time.Second,
	}
	if mutate != nil {
		mutate(&opts)
	}
	drv, err := acp.New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	events := collect(t, drv)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = drv.Close(ctx)
	})
	return drv, events
}

// collect drains the driver's event stream into a channel for the whole test.
func collect(t *testing.T, drv *acp.Driver) <-chan harness.Event {
	t.Helper()
	out := make(chan harness.Event, 4096)
	go func() {
		defer close(out)
		for ev := range drv.Events() {
			out <- ev
		}
	}()
	return out
}

// waitEvent waits for one event satisfying want, discarding others.
func waitEvent(t *testing.T, events <-chan harness.Event, timeout time.Duration, want func(harness.Event) bool) harness.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed before match")
			}
			if want(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for event")
			return nil
		}
	}
}

// TestCapabilitiesAndResume covers the per-process session posture: limit
// signal advertised, and a typed not-supported resume error.
func TestCapabilitiesAndResume(t *testing.T) {
	drv, _ := newDriver(t, "work", nil)
	if got := drv.Capabilities(); !got.LimitSignal {
		t.Fatal("LimitSignal must be true for the ACP driver")
	}
	err := drv.Resume(context.Background(), "some-session")
	if !errors.Is(err, acp.ErrResumeNotSupported) {
		t.Fatalf("Resume error = %v, want ErrResumeNotSupported", err)
	}
}

// TestPromptStopSettled is the anchor scenario: a prompt answered by the
// protocol's stop reason settles the run, with tool and message milestones
// observed on the way and none of them settling it early.
func TestPromptStopSettled(t *testing.T) {
	drv, events := newDriver(t, "work", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	out, err := drv.Run(ctx, "do the work")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome kind = %s, want settled", out.Kind)
	}
	if out.Aborted {
		t.Fatal("outcome must not be aborted")
	}
	if !out.AttemptConsumed {
		t.Fatal("settled turn must consume an attempt")
	}
	if out.Stats == nil || out.Stats.InputTokens != 100 || out.Stats.TotalTokens != 120 {
		t.Fatalf("per-turn stats = %+v, want usage from the stop response", out.Stats)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatal("run settled before the agent did any work")
	}

	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		_, ok := ev.(harness.ToolExecutionStartedEvent)
		return ok && ev.(harness.ToolExecutionStartedEvent).ToolName == "run tests"
	})
	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		ended, ok := ev.(harness.ToolExecutionEndedEvent)
		return ok && ended.ToolName == "run tests" && !ended.IsError
	})
	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		msg, ok := ev.(harness.MessageCompletedEvent)
		return ok && msg.Role == "assistant" && msg.Text == "work finished"
	})
	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		settled, ok := ev.(harness.AgentSettledEvent)
		return ok && !settled.Aborted
	})
}

// TestUpdateStreamDoesNotSettleEarly is the red anchor: an agent streaming
// update after update must not settle the run until the stop response
// arrives. The driver keeps waiting while chunks flow.
func TestUpdateStreamDoesNotSettleEarly(t *testing.T) {
	drv, events := newDriver(t, "stream", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runDone := make(chan harness.Outcome, 1)
	go func() {
		out, err := drv.Run(ctx, "stream for a while")
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		runDone <- out
	}()

	// Wait until at least three streamed steps have been observed live,
	// then assert the run is still in flight: updates are progress, not
	// completion.
	steps := 0
	texts := []string{}
	waitEvent(t, events, 5*time.Second, func(ev harness.Event) bool {
		if _, ok := ev.(harness.ToolExecutionStartedEvent); ok {
			steps++
		}
		if msg, ok := ev.(harness.MessageCompletedEvent); ok {
			texts = append(texts, msg.Text)
		}
		return steps >= 3
	})
	select {
	case out := <-runDone:
		t.Fatalf("run settled after streamed updates without a stop: %+v", out)
	case <-time.After(150 * time.Millisecond):
	}

	out := <-runDone
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome kind = %s, want settled", out.Kind)
	}
	// The whole stream must have been delivered: one flushed message per
	// streamed step, plus the settle event. The final events may still be
	// in flight, so poll with a deadline.
	deadline := time.After(2 * time.Second)
	seenSettled := false
	for {
		if seenSettled {
			want := "chunk 0; chunk 1; chunk 2; chunk 3; chunk 4; chunk 5; chunk 6; chunk 7; chunk 8; chunk 9; "
			got := strings.Join(texts, "")
			if got == want {
				return
			}
			t.Fatalf("stream incomplete: text=%q", got)
		}
		select {
		case ev := <-events:
			switch e := ev.(type) {
			case harness.MessageCompletedEvent:
				texts = append(texts, e.Text)
			case harness.AgentSettledEvent:
				seenSettled = true
			}
		case <-deadline:
			got := strings.Join(texts, "")
			t.Fatalf("timed out waiting for settle: text=%q settled=%v", got, seenSettled)
		}
	}
}

// TestPermissionAutoDenied covers the unattended posture: a permission
// request is denied without interaction, surfaced as a diagnostic event, and
// the agent still completes its turn.
func TestPermissionAutoDenied(t *testing.T) {
	drv, events := newDriver(t, "permission", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := drv.Run(ctx, "needs permission")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome kind = %s, want settled", out.Kind)
	}
	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		diag, ok := ev.(harness.DiagnosticEvent)
		return ok && diag.Message == "permission auto-denied: run dangerous tool"
	})
}

// TestInterruptAborts covers Abort → session/cancel: an agent that honors
// the interrupt answers cancelled, which surfaces as a settled, aborted run.
func TestInterruptAborts(t *testing.T) {
	for _, behavior := range []string{"stream", "cancel-error"} {
		t.Run(behavior, func(t *testing.T) { testInterruptAborts(t, behavior) })
	}
}

func testInterruptAborts(t *testing.T, behavior string) {
	t.Helper()
	drv, events := newDriver(t, behavior, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runDone := make(chan harness.Outcome, 1)
	go func() {
		out, err := drv.Run(ctx, "long turn")
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		runDone <- out
	}()

	waitEvent(t, events, 5*time.Second, func(ev harness.Event) bool {
		_, ok := ev.(harness.ToolExecutionStartedEvent)
		return ok
	})
	if err := drv.Abort(ctx); err != nil {
		t.Fatalf("Abort: %v", err)
	}

	out := <-runDone
	if out.Kind != harness.OutcomeSettled || !out.Aborted {
		t.Fatalf("outcome = %+v, want settled+aborted", out)
	}
	waitEvent(t, events, time.Second, func(ev harness.Event) bool {
		settled, ok := ev.(harness.AgentSettledEvent)
		return ok && settled.Aborted
	})
}

func TestUnrequestedPromptCancellationFails(t *testing.T) {
	drv, _ := newDriver(t, "unrequested-cancel-error", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := drv.Run(ctx, "do not abort")
	if err == nil || out.Kind != harness.OutcomeFailed || out.Aborted {
		t.Fatalf("Run = (%+v, %v), want prompt failure", out, err)
	}
}

// TestIgnoreInterruptStillSettles covers an agent that ignores session/cancel:
// Abort stays advisory, the turn keeps running, and the driver still reports
// the eventual stop as a clean settle.
func TestIgnoreInterruptStillSettles(t *testing.T) {
	drv, _ := newDriver(t, "ignore-interrupt", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runDone := make(chan harness.Outcome, 1)
	go func() {
		out, err := drv.Run(ctx, "keep going")
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		runDone <- out
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := drv.Abort(ctx); err == nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("Abort never succeeded")
		}
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case out := <-runDone:
		if out.Kind != harness.OutcomeSettled || out.Aborted {
			t.Fatalf("outcome = %+v, want settled and not aborted", out)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run never settled after ignored interrupt")
	}
}

// groupAlive reports whether any process still exists in the group.
func groupAlive(pgid int) bool {
	return proc.GroupAlive(pgid)
}

// TestSilentAgentWatchdogKills covers the silence path: an agent that
// accepts the prompt and then goes silent is killed by the watchdog via the
// group kill ladder and reported as a retryable watchdog kill.
func TestSilentAgentWatchdogKills(t *testing.T) {
	var pgids sync.Map
	drv, _ := newDriver(t, "silent", func(o *acp.Options) {
		o.SilenceAfter = 400 * time.Millisecond
		o.Persist = func(pgid int, _ string) error { pgids.Store(pgid, true); return nil }
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := drv.Run(ctx, "say anything")
	if err == nil && out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome = %+v err=%v, want watchdog_killed", out, err)
	}
	if out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome kind = %s, want watchdog_killed", out.Kind)
	}
	if !out.Retryable {
		t.Fatal("watchdog kill must be retryable")
	}

	// The kill ladder must have reached the process group.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		pgids.Range(func(k, _ any) bool {
			if pid, ok := k.(int); ok && groupAlive(pid) {
				alive = true
			}
			return true
		})
		if !alive {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("process group survived the kill ladder")
}

// TestQuietToolCallIsNotAStall pins that a tool call that stays in progress
// without output for longer than the silence window is not killed.
func TestQuietToolCallIsNotAStall(t *testing.T) {
	drv, _ := newDriver(t, "quiet-tool", func(o *acp.Options) {
		o.SilenceAfter = 300 * time.Millisecond
		o.MaxRun = 10 * time.Second
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := drv.Run(ctx, "build")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %+v err=%v, want settled (quiet tool call killed as a stall)", out, err)
	}
}

// TestQuietToolCallStillBoundedByMaxRun pins that the exemption is bounded by
// the per-turn deadline.
func TestQuietToolCallStillBoundedByMaxRun(t *testing.T) {
	drv, _ := newDriver(t, "quiet-tool", func(o *acp.Options) {
		o.SilenceAfter = 100 * time.Millisecond
		o.MaxRun = 500 * time.Millisecond
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _ := drv.Run(ctx, "wedge")
	if out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome kind = %s, want watchdog_killed at MaxRun", out.Kind)
	}
}

// TestRunCancelStillKillsGroup covers the cancelled-run path: Run returns
// on ctx cancellation, and the kill ladder — run on a background context —
// still takes down the agent process group after the run context is dead.
func TestRunCancelStillKillsGroup(t *testing.T) {
	var pgidOf sync.Map
	drv, _ := newDriver(t, "silent", func(o *acp.Options) {
		o.SilenceAfter = 10 * time.Second // only the cancel path may kill
		o.Persist = func(pgid int, _ string) error { pgidOf.Store(pgid, true); return nil }
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan harness.Outcome, 1)
	go func() {
		out, _ := drv.Run(ctx, "will be cancelled")
		runDone <- out
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case out := <-runDone:
		if out.Kind != harness.OutcomeFailed || !errors.Is(out.Err, context.Canceled) {
			t.Fatalf("outcome = %+v, want failed with context.Canceled", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run never returned after cancellation")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		pgidOf.Range(func(k, _ any) bool {
			if pid, ok := k.(int); ok && groupAlive(pid) {
				alive = true
			}
			return true
		})
		if !alive {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("process group survived the kill ladder after run-context cancel")
}

// TestStopRacingExitStillSettles covers the exit race: a stop response
// written immediately before process exit must still settle the run inside
// the flush window, not conclude as an unsettled process exit.
func TestStopRacingExitStillSettles(t *testing.T) {
	drv, _ := newDriver(t, "stop-die", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := drv.Run(ctx, "answer then die")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome kind = %s, want settled", out.Kind)
	}
}

// TestMatrix drives every fake-agent behavior through Run and checks the
// typed outcome; it is the regression net over the mappings documented in
// the package comment.
func TestMatrix(t *testing.T) {
	tests := []struct {
		behavior  string
		wantKind  harness.OutcomeKind
		wantAbort bool
	}{
		{behavior: "work", wantKind: harness.OutcomeSettled},
		{behavior: "stream", wantKind: harness.OutcomeSettled},
		{behavior: "permission", wantKind: harness.OutcomeSettled},
		{behavior: "error", wantKind: harness.OutcomeFailed},
		{behavior: "ignore-interrupt", wantKind: harness.OutcomeSettled},
	}
	for _, tt := range tests {
		t.Run(tt.behavior, func(t *testing.T) {
			drv, _ := newDriver(t, tt.behavior, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			out, err := drv.Run(ctx, "matrix turn")
			if out.Kind != tt.wantKind {
				t.Fatalf("outcome kind = %s (err %v), want %s", out.Kind, err, tt.wantKind)
			}
			if out.Aborted != tt.wantAbort {
				t.Fatalf("outcome aborted = %v, want %v", out.Aborted, tt.wantAbort)
			}
			stats, serr := drv.SessionStats(ctx)
			if serr != nil {
				t.Fatalf("SessionStats: %v", serr)
			}
			if stats.SessionID == "" {
				t.Fatal("SessionStats must carry the backend session id")
			}
		})
	}
}

// TestStartCreatesSessionAndStatsRecords covers the explicit Start path and
// per-turn stats recording through the recorder seam.
func TestStartCreatesSessionAndStatsRecords(t *testing.T) {
	recorder := &statsRecorder{}
	drv, _ := newDriver(t, "work", func(o *acp.Options) { o.Stats = recorder })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := drv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	out, err := drv.Run(ctx, "record my stats")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome kind = %s, want settled", out.Kind)
	}
	if got := recorder.recorded(); got != 1 {
		t.Fatalf("RecordTurnStats calls = %d, want 1", got)
	}
	stats, err := drv.SessionStats(ctx)
	if err != nil {
		t.Fatalf("SessionStats: %v", err)
	}
	if stats.InputTokens != 100 {
		t.Fatalf("stats input tokens = %d, want 100", stats.InputTokens)
	}
}

type statsRecorder struct {
	mu   sync.Mutex
	seen int
}

func (s *statsRecorder) RecordTurnStats(string, harness.SessionStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen++
}

func (s *statsRecorder) recorded() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen
}

// TestLookup covers the harness-name → argv registry.
func TestLookup(t *testing.T) {
	tests := []struct {
		name    string
		want    []string
		wantErr bool
	}{
		{name: "codex", want: []string{"codex-acp"}},
		{name: "opencode", want: []string{"opencode", "acp"}},
		{name: "gemini", want: []string{"gemini", "--acp"}},
		{name: "no-such-agent", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := acp.Lookup(tt.name)
			if tt.wantErr {
				if err == nil {
					t.Fatal("Lookup should fail for unknown agent")
				}
				return
			}
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Lookup(%q) = %v, want %v", tt.name, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("Lookup(%q) = %v, want %v", tt.name, got, tt.want)
				}
			}
		})
	}
}

// TestNewRequiresArgv covers configuration validation.
func TestNewRequiresArgv(t *testing.T) {
	if _, err := acp.New(acp.Options{}); err == nil {
		t.Fatal("New with no argv and no agent name must fail")
	}
	if _, err := acp.New(acp.Options{Agent: "no-such-agent"}); err == nil {
		t.Fatal("New with unknown agent name must fail")
	}
}

// TestCloseIsIdempotent covers teardown.
func TestCloseIsIdempotent(t *testing.T) {
	drv, _ := newDriver(t, "work", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := drv.Close(ctx); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := drv.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestPersistenceFailurePreventsACPStart(t *testing.T) {
	failure := errors.New("checkpoint unavailable")
	pid := 0
	drv, _ := newDriver(t, "work", func(o *acp.Options) { o.Persist = func(pgid int, _ string) error { pid = pgid; return failure } })
	if err := drv.Start(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("ACP start error = %v", err)
	}
	if pid <= 1 || proc.GroupAlive(pid) {
		t.Fatalf("untracked ACP group %d survived", pid)
	}
}

func TestResumeLoadsBackendSessionBeforePrompt(t *testing.T) {
	drv, _ := newDriver(t, "resume-work", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := drv.Resume(ctx, "durable-backend-thread"); err != nil {
		t.Fatal(err)
	}
	stats, err := drv.SessionStats(ctx)
	if err != nil || stats.SessionID != "durable-backend-thread" {
		t.Fatalf("loaded session identity lost: %+v, %v", stats, err)
	}
	outcome, err := drv.Run(ctx, "continue the saved conversation")
	if err != nil || outcome.Kind != harness.OutcomeSettled {
		t.Fatalf("resumed turn = %+v, %v", outcome, err)
	}
}

func TestStartLoadsConfiguredSession(t *testing.T) {
	drv, _ := newDriver(t, "resume-work", func(opts *acp.Options) { opts.SessionID = "restored-session" })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := drv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stats, err := drv.SessionStats(ctx)
	if err != nil || stats.SessionID != "restored-session" {
		t.Fatalf("Start created a replacement thread: %+v, %v", stats, err)
	}
}

func TestLoadSessionDistinguishesMissingConversationFromInfrastructureFailure(t *testing.T) {
	for _, tt := range []struct {
		behavior string
		missing  bool
	}{{"resume-missing", true}, {"resume-empty-rollout", true}, {"resume-internal-error", false}} {
		t.Run(tt.behavior, func(t *testing.T) {
			drv, _ := newDriver(t, tt.behavior, func(opts *acp.Options) { opts.SessionID = "saved-id" })
			err := drv.Start(t.Context())
			if err == nil || errors.Is(err, acp.ErrSessionNotFound) != tt.missing {
				t.Fatalf("session/load error misclassified: %v", err)
			}
		})
	}
}

func TestResumedTurnDoesNotTreatReplayAsNewOutput(t *testing.T) {
	drv, events := newDriver(t, "resume-work", func(opts *acp.Options) { opts.SessionID = "saved-session" })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := drv.Run(ctx, "continue"); err != nil {
		t.Fatal(err)
	}
	for {
		ev := waitEvent(t, events, time.Second, func(harness.Event) bool { return true })
		switch tool := ev.(type) {
		case harness.ToolExecutionStartedEvent:
			if tool.ToolName == "historical tool" {
				t.Fatal("replayed tool appeared as live work")
			}
		case harness.ToolExecutionEndedEvent:
			if tool.ToolName == "historical tool" {
				t.Fatal("replayed tool completion appeared as live work")
			}
		}
		if message, ok := ev.(harness.MessageCompletedEvent); ok && strings.Contains(message.Text, "old replayed") {
			t.Fatal("replayed history was emitted as a new turn message")
		}
		if _, ok := ev.(harness.AgentSettledEvent); ok {
			break
		}
	}
}

func TestResumeWithoutHistoryAndAdvertisedMethodFallback(t *testing.T) {
	for _, behavior := range []string{"resume-native", "resume-no-method"} {
		t.Run(behavior, func(t *testing.T) {
			drv, _ := newDriver(t, behavior, func(opts *acp.Options) { opts.SessionID = "persisted-session" })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := drv.Start(ctx); err != nil {
				t.Fatal(err)
			}
			result, err := drv.Run(ctx, "continue")
			stats, statsErr := drv.SessionStats(ctx)
			if err != nil || statsErr != nil || result.Kind != harness.OutcomeSettled || stats.SessionID != "persisted-session" {
				t.Fatalf("resume negotiation failed: %+v, %+v, %v, %v", result, stats, err, statsErr)
			}
		})
	}
}

func TestInstalledCodexRestoresSavedSession(t *testing.T) {
	if os.Getenv("LAMBE_TEST_CODEX") != "1" {
		t.Skip("set LAMBE_TEST_CODEX=1 with a saved smoke session")
	}
	id, dir := os.Getenv("LAMBE_CODEX_SESSION"), os.Getenv("LAMBE_CODEX_CWD")
	if id == "" || dir == "" {
		t.Fatal("LAMBE_CODEX_SESSION and LAMBE_CODEX_CWD are required")
	}
	if _, err := exec.LookPath("codex-acp"); err != nil {
		t.Fatal(err)
	}
	drv, _ := newDriver(t, "", func(opts *acp.Options) {
		opts.Argv = []string{"codex-acp"}
		opts.SessionID = id
		opts.Dir = dir
		opts.CallTimeout = 30 * time.Second
		opts.Stderr = os.Stderr
	})
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	if err := drv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stats, err := drv.SessionStats(ctx)
	if err != nil || stats.SessionID != id {
		t.Fatalf("installed adapter lost saved conversation: %+v, %v", stats, err)
	}
}

func TestCanceledRunDoesNotSpawnAgent(t *testing.T) {
	drv, _ := newDriver(t, "work", func(opts *acp.Options) {
		opts.Persist = func(int, string) error { t.Fatal("spawned an agent for a canceled turn"); return nil }
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := drv.Run(ctx, "should never be sent")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled run error=%v", err)
	}
}

func TestStartRejectsMissingBackendSessionIdentity(t *testing.T) {
	drv, _ := newDriver(t, "empty-session", nil)
	if err := drv.Start(t.Context()); err == nil {
		t.Fatal("accepted an agent with no resumable session identity")
	}
}

func TestPromptLimitSuspected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		behavior string
		wantMax  time.Duration
	}{
		{"horizon fallback", "rate-limit", 20 * time.Minute},
		{"parsed retry-after", "rate-limit-reset", 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drv, _ := newDriver(t, tc.behavior, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Now()
			out, err := drv.Run(ctx, "trigger limit")
			if err != nil {
				t.Fatalf("Run returned error %v, want nil (typed OutcomeLimitSuspected)", err)
			}
			if out.Kind != harness.OutcomeLimitSuspected || !out.Retryable || out.AttemptConsumed {
				t.Fatalf("outcome = %+v, want retryable OutcomeLimitSuspected without AttemptConsumed", out)
			}
			if out.Confidence <= 0 {
				t.Fatalf("confidence = %v, want > 0", out.Confidence)
			}
			if !out.WakeAt.After(start) || out.WakeAt.After(start.Add(tc.wantMax)) {
				t.Fatalf("WakeAt = %v, want in (%v, %v]", out.WakeAt, start, start.Add(tc.wantMax))
			}
		})
	}
}

func TestPromptProviderDown(t *testing.T) {
	drv, _ := newDriver(t, "outage", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := drv.Run(ctx, "meet an outage")
	if err != nil || out.Kind != harness.OutcomeProviderDown || !out.Retryable || out.AttemptConsumed || out.Err == nil {
		t.Fatalf("outcome = %+v, %v; want a retryable outage without AttemptConsumed", out, err)
	}
}

// TestRunAfterCancelledRunStartsFreshAgent pins that a Run issued right after
// a cancelled one never reuses the agent whose kill ladder was just claimed:
// the dying process would consume the new run's attempt.
func TestRunAfterCancelledRunStartsFreshAgent(t *testing.T) {
	var spawns atomic.Int32
	drv, _ := newDriver(t, "silent", func(o *acp.Options) {
		o.SilenceAfter = 10 * time.Second // only the cancel path may kill
		o.Persist = func(int, string) error { spawns.Add(1); return nil }
	})

	first, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = drv.Run(first, "will be cancelled")
	}()
	time.Sleep(200 * time.Millisecond)
	cancelFirst()
	<-firstDone

	second, cancelSecond := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelSecond()
	_, _ = drv.Run(second, "must not reuse the dying agent")
	if got := spawns.Load(); got != 2 {
		t.Fatalf("agent processes spawned = %d, want 2: the second run reused the agent being killed", got)
	}
}
