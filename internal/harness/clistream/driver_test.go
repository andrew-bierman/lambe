// SPDX-License-Identifier: GPL-3.0-or-later

package clistream_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
	"github.com/andrew-bierman/lambe/internal/proc"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fakecli")
	if err != nil {
		panic(err)
	}
	fakeBin = filepath.Join(dir, "fakecli")
	if out, err := exec.Command("go", "build", "-o", fakeBin, "./fakecli").CombinedOutput(); err != nil { // #nosec G204 -- fixed in-tree package
		panic(string(out))
	}
	code := m.Run()
	if err := goleak.Find(); err != nil && code == 0 {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		code = 1
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

var protocols = []clistream.Protocol{clistream.ProtocolClaude, clistream.ProtocolAgy}

// eachProtocol runs one contract test against both CLIs.
func eachProtocol(t *testing.T, fn func(t *testing.T, opts clistream.Options)) {
	t.Helper()
	for _, p := range protocols {
		t.Run(p.String(), func(t *testing.T) {
			t.Parallel()
			fn(t, options(t, p))
		})
	}
}

func options(t *testing.T, p clistream.Protocol) clistream.Options {
	t.Helper()
	return clistream.Options{
		Protocol: p, Argv: []string{fakeBin, p.String()}, Dir: t.TempDir(),
		Env: append(os.Environ(), "LAMBE_FAKE_DIR="+t.TempDir()),
	}
}

func open(t *testing.T, opts clistream.Options) *clistream.Driver {
	t.Helper()
	d, err := clistream.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := d.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return d
}

func run(t *testing.T, d *clistream.Driver, prompt string) harness.Outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, _ := d.Run(ctx, prompt)
	return out
}

func settle(t *testing.T, d *clistream.Driver, prompt string) harness.Outcome {
	t.Helper()
	out := run(t, d, prompt)
	if out.Kind != harness.OutcomeSettled || out.Aborted {
		t.Fatalf("%q: outcome %v (aborted=%t): %v", prompt, out.Kind, out.Aborted, out.Err)
	}
	return out
}

func sessionID(t *testing.T, d *clistream.Driver) string {
	t.Helper()
	stats, err := d.SessionStats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return stats.SessionID
}

// drain returns every event already queued.
func drain(d *clistream.Driver) []harness.Event {
	var out []harness.Event
	for {
		select {
		case ev := <-d.Events():
			out = append(out, ev)
		default:
			return out
		}
	}
}

func lastMessage(events []harness.Event) string {
	text := ""
	for _, ev := range events {
		if m, ok := ev.(harness.MessageCompletedEvent); ok {
			text = m.Text
		}
	}
	return text
}

func hasEvent[E harness.Event](events []harness.Event, match func(E) bool) bool {
	return slices.ContainsFunc(events, func(ev harness.Event) bool {
		e, ok := ev.(E)
		return ok && match(e)
	})
}

// waitEvent reads events until one matches.
func waitEvent[E harness.Event](t *testing.T, d *clistream.Driver) {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case ev := <-d.Events():
			if _, ok := ev.(E); ok {
				return
			}
		case <-timeout:
			var want E
			t.Fatalf("no %T", want)
		}
	}
}

func TestTurnsShareOneConversation(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		var groups []int
		opts.Persist = func(pgid int, _ string) error { groups = append(groups, pgid); return nil }
		d := open(t, opts)
		if err := d.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		id := sessionID(t, d)
		if id == "" {
			t.Fatal("no conversation ID before the first prompt")
		}
		if len(groups) != 1 || !proc.GroupAlive(groups[0]) {
			t.Fatalf("persisted process groups %v", groups)
		}
		out := settle(t, d, "one")
		if out.Stats == nil || out.Stats.TotalTokens != 50 {
			t.Fatalf("first turn stats %+v", out.Stats)
		}
		events := drain(d)
		if got := lastMessage(events); got != "echo: one" {
			t.Fatalf("answer %q", got)
		}
		if !hasEvent(events, func(e harness.TurnStartedEvent) bool {
			return e.ThreadID == id && e.TurnID != "" && e.PGID == groups[0]
		}) {
			t.Fatalf("no identified turn start in %+v", events)
		}
		if _, ok := events[len(events)-1].(harness.AgentSettledEvent); !ok {
			t.Fatalf("last event %T, want settled", events[len(events)-1])
		}
		if out := settle(t, d, "two"); out.Stats.TotalTokens != 100 || out.Stats.SessionID != id {
			t.Fatalf("second turn stats %+v", out.Stats)
		}
		if len(groups) != 1 {
			t.Fatalf("agent restarted between turns: %v", groups)
		}
	})
}

func TestWorkspaceAndEnvironmentReachTheAgent(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		opts.Env = append(opts.Env, "GIT_AUTHOR_NAME=Lambe Agent")
		d := open(t, opts)
		settle(t, d, "env GIT_AUTHOR_NAME")
		dir, err := filepath.EvalSymlinks(opts.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := lastMessage(drain(d)); got != "Lambe Agent "+dir {
			t.Fatalf("agent saw %q", got)
		}
	})
}

func TestCommandFlagsPrecedeProtocolFlags(t *testing.T) {
	for _, tt := range []struct {
		protocol clistream.Protocol
		want     string
	}{
		{clistream.ProtocolClaude, "-verbose -p --input-format stream-json --output-format stream-json --verbose --include-partial-messages --replay-user-messages --session-id ID"},
		{clistream.ProtocolAgy, "-verbose --input-format stream-json --output-format stream-json"},
	} {
		opts := options(t, tt.protocol)
		opts.Argv = append(opts.Argv, "-verbose")
		d := open(t, opts)
		settle(t, d, "args")
		if got := strings.ReplaceAll(lastMessage(drain(d)), sessionID(t, d), "ID"); got != tt.want {
			t.Errorf("%s flags %q, want %q", tt.protocol, got, tt.want)
		}
	}
}

func TestResumeKeepsTheConversation(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		first := open(t, opts)
		settle(t, first, "one")
		opts.SessionID = sessionID(t, first)
		if err := first.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		var persisted string
		opts.Persist = func(_ int, session string) error { persisted = session; return nil }
		second := open(t, opts)
		settle(t, second, "two")
		if got := sessionID(t, second); got != opts.SessionID || persisted != opts.SessionID {
			t.Fatalf("resumed %q (persisted %q), want %q", got, persisted, opts.SessionID)
		}
		third := open(t, options(t, opts.Protocol))
		if err := third.Resume(t.Context(), ""); err == nil {
			t.Fatal("resumed an unnamed conversation")
		}
	})
}

func TestMissingConversationIsTyped(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		opts.SessionID = "gone"
		d := open(t, opts)
		if err := d.Start(t.Context()); !errors.Is(err, clistream.ErrSessionUnavailable) {
			t.Fatalf("start: %v", err)
		}
	})
}

func TestAgentThatExitedBetweenTurnsIsResumed(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		var groups []int
		opts.Persist = func(pgid int, _ string) error { groups = append(groups, pgid); return nil }
		d := open(t, opts)
		settle(t, d, "one")
		id := sessionID(t, d)
		if err := proc.TerminateGroup(t.Context(), groups[0], time.Second); err != nil {
			t.Fatal(err)
		}
		// The driver notices the exit when stdout closes; until then a prompt
		// may still reach the dead process and fail as a retryable exit.
		deadline := time.Now().Add(10 * time.Second)
		for run(t, d, "two").Kind != harness.OutcomeSettled {
			if time.Now().After(deadline) {
				t.Fatal("agent never came back")
			}
		}
		if got := sessionID(t, d); got != id || len(groups) != 2 {
			t.Fatalf("conversation %q after restart (groups %v), want %q", got, groups, id)
		}
	})
}

func TestPersistFailureStopsTheAgentBeforePrompting(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		group := 0
		opts.Persist = func(pgid int, _ string) error { group = pgid; return errors.New("disk full") }
		d := open(t, opts)
		if err := d.Start(t.Context()); !errors.Is(err, proc.ErrBindingUnavailable) {
			t.Fatalf("start: %v", err)
		}
		if proc.GroupAlive(group) {
			t.Fatal("unrecorded agent is still running")
		}
	})
}

func TestStartTimeout(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		opts.Env = append(opts.Env, "LAMBE_FAKE_START=hang")
		opts.StartTimeout = 200 * time.Millisecond
		if err := open(t, opts).Start(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("start: %v", err)
		}
	})
}

func TestSteerJoinsTheRunningTurn(t *testing.T) {
	want := map[clistream.Protocol]string{
		clistream.ProtocolClaude: "steered: hurry",
		clistream.ProtocolAgy:    "echo: hurry",
	}
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		d := open(t, opts)
		if err := d.Steer(t.Context(), "too early"); err == nil {
			t.Fatal("steered an idle agent")
		}
		done := make(chan harness.Outcome, 1)
		go func() {
			out, _ := d.Run(t.Context(), "sleep")
			done <- out
		}()
		waitEvent[harness.ToolExecutionStartedEvent](t, d)
		if err := d.Steer(t.Context(), "hurry"); err != nil {
			t.Fatal(err)
		}
		if out := <-done; out.Kind != harness.OutcomeSettled {
			t.Fatalf("outcome %v: %v", out.Kind, out.Err)
		}
		if got := lastMessage(drain(d)); got != want[opts.Protocol] {
			t.Fatalf("turn ended on %q, want %q", got, want[opts.Protocol])
		}
	})
}

func TestAbortSettlesAndTheConversationContinues(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		d := open(t, opts)
		if err := d.Abort(t.Context()); err != nil {
			t.Fatalf("abort while idle: %v", err)
		}
		done := make(chan harness.Outcome, 1)
		go func() {
			out, _ := d.Run(t.Context(), "sleep")
			done <- out
		}()
		waitEvent[harness.ToolExecutionStartedEvent](t, d)
		if err := d.Abort(t.Context()); err != nil {
			t.Fatal(err)
		}
		if out := <-done; out.Kind != harness.OutcomeSettled || !out.Aborted {
			t.Fatalf("outcome %v aborted=%t: %v", out.Kind, out.Aborted, out.Err)
		}
		id := sessionID(t, d)
		settle(t, d, "again")
		if got := sessionID(t, d); got != id {
			t.Fatalf("conversation changed from %q to %q", id, got)
		}
	})
}

func TestWatchdog(t *testing.T) {
	for _, tt := range []struct {
		name, prompt    string
		silence, maxRun time.Duration
		want            harness.OutcomeKind
	}{
		{"quiet tool is alive", "quiet 900ms", 300 * time.Millisecond, 20 * time.Second, harness.OutcomeSettled},
		{"silence without a tool", "stall", 300 * time.Millisecond, 0, harness.OutcomeWatchdogKilled},
		{"max run bounds a tool", "sleep", 100 * time.Millisecond, 500 * time.Millisecond, harness.OutcomeWatchdogKilled},
		{"agent ignoring SIGTERM", "stubborn", 300 * time.Millisecond, 0, harness.OutcomeWatchdogKilled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachProtocol(t, func(t *testing.T, opts clistream.Options) {
				group := 0
				opts.Persist = func(pgid int, _ string) error { group = pgid; return nil }
				opts.SilenceAfter, opts.MaxRun = tt.silence, tt.maxRun
				d := open(t, opts)
				out := run(t, d, tt.prompt)
				if out.Kind != tt.want {
					t.Fatalf("outcome %v: %v", out.Kind, out.Err)
				}
				killed := tt.want == harness.OutcomeWatchdogKilled
				if killed && (!out.Retryable || !out.AttemptConsumed) {
					t.Fatalf("kill must be a consumed, retryable attempt: %+v", out)
				}
				if killed == proc.GroupAlive(group) {
					t.Fatalf("agent alive=%t after %v", !killed, out.Kind)
				}
			})
		})
	}
}

func TestCrashReportsStderr(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		out := run(t, open(t, opts), "exit")
		if out.Kind != harness.OutcomeProcessExited || out.ExitClean || !out.Retryable {
			t.Fatalf("outcome %+v", out)
		}
		if out.Err == nil || !strings.Contains(out.Err.Error(), "fake crash") || !strings.Contains(out.Err.Error(), "exit status 3") {
			t.Fatalf("exit unexplained: %v", out.Err)
		}
	})
}

func TestForeignOutputDoesNotEndTheTurn(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		d := open(t, opts)
		settle(t, d, "garbage")
		if !hasEvent(drain(d), func(e harness.DiagnosticEvent) bool { return strings.Contains(e.Message, "ignored") }) {
			t.Fatal("foreign output left no diagnostic")
		}
	})
}

func TestCancelledRunStopsTheAgent(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		group := 0
		opts.Persist = func(pgid int, _ string) error { group = pgid; return nil }
		d := open(t, opts)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			for ev := range d.Events() {
				if _, ok := ev.(harness.ToolExecutionStartedEvent); ok {
					cancel()
				}
			}
		}()
		out, err := d.Run(ctx, "sleep")
		if out.Kind != harness.OutcomeFailed || !errors.Is(err, context.Canceled) {
			t.Fatalf("outcome %v: %v", out.Kind, err)
		}
		if proc.GroupAlive(group) {
			t.Fatal("agent survived a cancelled run")
		}
	})
}

func TestCloseDuringATurn(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		d := open(t, opts)
		done := make(chan harness.Outcome, 1)
		go func() {
			out, _ := d.Run(t.Context(), "sleep")
			done <- out
		}()
		waitEvent[harness.ToolExecutionStartedEvent](t, d)
		if err := d.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if out := <-done; out.Kind != harness.OutcomeProcessExited {
			t.Fatalf("outcome %v", out.Kind)
		}
		for range d.Events() { // must be closed
		}
		if err := d.Start(t.Context()); err == nil {
			t.Fatal("closed driver restarted")
		}
	})
}

func TestClaudePermissionRequestsAreDenied(t *testing.T) {
	for _, tt := range []struct{ prompt, answer string }{{"ask", "deny"}, {"denied", ""}} {
		d := open(t, options(t, clistream.ProtocolClaude))
		settle(t, d, tt.prompt)
		events := drain(d)
		if got := lastMessage(events); got != tt.answer {
			t.Errorf("%s: host answered %q, want %q", tt.prompt, got, tt.answer)
		}
		if !hasEvent(events, func(e harness.DiagnosticEvent) bool { return e.Message == "permission auto-denied: Bash" }) {
			t.Errorf("%s: denial left no diagnostic: %+v", tt.prompt, events)
		}
	}
}

func TestClaudeUsageLimitWaitEndsTheTurn(t *testing.T) {
	d := open(t, options(t, clistream.ProtocolClaude))
	out := run(t, d, "usage-limit")
	if out.Kind != harness.OutcomeLimitSuspected || out.AttemptConsumed || out.Confidence != 1 {
		t.Fatalf("outcome %+v", out)
	}
	if wait := time.Until(out.WakeAt); wait < 58*time.Minute || wait > 61*time.Minute {
		t.Fatalf("wake in %s, want the provider's hour", wait)
	}
}

func TestNewRejectsUnusableOptions(t *testing.T) {
	good := clistream.Options{Protocol: clistream.ProtocolClaude, Argv: []string{"claude"}, Dir: "."}
	for name, edit := range map[string]func(*clistream.Options){
		"protocol":   func(o *clistream.Options) { o.Protocol = 0 },
		"executable": func(o *clistream.Options) { o.Argv = nil },
		"workspace":  func(o *clistream.Options) { o.Dir = "" },
	} {
		opts := good
		edit(&opts)
		if _, err := clistream.New(opts); err == nil {
			t.Errorf("accepted options without a valid %s", name)
		}
	}
	d, err := clistream.New(good)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Capabilities().LimitSignal {
		t.Error("limit detection not advertised")
	}
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}
