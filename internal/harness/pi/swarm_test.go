package pi_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/pi"
)

// Records shared by the step scripts.
const (
	recStart   = `{"type":"agent_start"}`
	recEnd     = `{"type":"agent_end","willRetry":false}`
	recSettled = `{"type":"agent_settled","aborted":false}`
	recAborted = `{"type":"agent_settled","aborted":true}`
	recCleared = `{"type":"extension_ui_request","id":"s","method":"setStatus","statusKey":"swarm"}`
)

// swarmRec is a setStatus request carrying a pi-swarm status.
func swarmRec(text string) string {
	b, err := json.Marshal(map[string]string{
		"type": "extension_ui_request", "id": "s", "method": "setStatus", "statusKey": "swarm", "statusText": text,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Statuses as Pi 1.11.0 sends them, theme colors included.
var (
	swarmWorking = swarmRec("\x1b[38;5;5m⬡ \x1b[39mplan \x1b[38;5;2m2 working\x1b[39m\x1b[38;5;8m · 1 waiting\x1b[39m")
	swarmDone    = swarmRec("\x1b[38;5;5m⬡ \x1b[39mplan \x1b[38;5;2mdone\x1b[39m")
	swarmStopped = swarmRec("\x1b[38;5;5m⬡ \x1b[39mplan \x1b[38;5;8mstopped\x1b[39m")
)

// heldBy is a coordinator turn that starts a swarm and settles while the swarm
// reports status, followed by more steps.
func heldBy(status string, more ...string) []string {
	return append([]string{recStart, status, recEnd, recSettled}, more...)
}

// runBounded runs one prompt under a bound that only a hung driver reaches.
func runBounded(t *testing.T, d *pi.Driver) harness.Outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, _ := d.Run(ctx, "go")
	if ctx.Err() != nil {
		t.Fatalf("run never ended by itself (outcome %v)", out.Kind)
	}
	return out
}

// TestExtensionDialogsAreDismissed pins that every dialog is cancelled, so the
// tool call waiting on it returns, and that the dismissal is visible.
func TestExtensionDialogsAreDismissed(t *testing.T) {
	t.Parallel()
	tests := []struct{ method, request string }{
		{"select", `{"type":"extension_ui_request","id":"d1","method":"select","title":"Start swarm x?","options":["Start","Cancel"]}`},
		{"confirm", `{"type":"extension_ui_request","id":"d1","method":"confirm","title":"Start swarm x?","message":"All of it."}`},
		{"input", `{"type":"extension_ui_request","id":"d1","method":"input","title":"Start swarm x?","placeholder":"p"}`},
		{"editor", `{"type":"extension_ui_request","id":"d1","method":"editor","title":"Start swarm x?","prefill":"p"}`},
		{"not_yet_invented", `{"type":"extension_ui_request","id":"d1","method":"not_yet_invented","title":"Start swarm x?"}`},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			opts, logPath := testEnv(t, steps([]string{
				recStart,
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"swarm_plan"}`,
				tc.request,
				`await "extension_ui_response"`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"swarm_plan"}`,
				recEnd, recSettled,
			}), nil)
			d := pi.New(opts)
			t.Cleanup(func() { _ = d.Close(context.WithoutCancel(t.Context())) })
			collect := drainEvents(d)
			if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
				t.Fatalf("outcome = %v, want settled", out.Kind)
			}
			if log := readLog(t, logPath); !strings.Contains(log, `recv {"type":"extension_ui_response","id":"d1","cancelled":true}`) {
				t.Fatalf("dialog was not cancelled:\n%s", log)
			}
			var diagnosed bool
			for _, ev := range closeThenCollect(t, d, collect) {
				if diag, ok := ev.(harness.DiagnosticEvent); ok {
					diagnosed = strings.Contains(diag.Message, tc.method) && strings.Contains(diag.Message, "Start swarm x?")
				}
			}
			if !diagnosed {
				t.Fatal("no diagnostic event names the dismissed dialog")
			}
		})
	}
}

// TestFireAndForgetRequestsAreNotAnswered pins that display-only requests get
// no response but still reach the event stream.
func TestFireAndForgetRequestsAreNotAnswered(t *testing.T) {
	t.Parallel()
	opts, logPath := testEnv(t, steps([]string{
		recStart,
		`{"type":"extension_ui_request","id":"n1","method":"notify","message":"hello","notifyType":"info"}`,
		`{"type":"extension_ui_request","id":"n2","method":"setStatus","statusKey":"other","statusText":"busy"}`,
		`{"type":"extension_ui_request","id":"n3","method":"setWidget","widgetKey":"w","widgetLines":["a"]}`,
		`{"type":"extension_ui_request","id":"n4","method":"setTitle","title":"t"}`,
		`{"type":"extension_ui_request","id":"n5","method":"set_editor_text","text":"x"}`,
		recEnd, recSettled,
	}), nil)
	d := pi.New(opts)
	t.Cleanup(func() { _ = d.Close(context.WithoutCancel(t.Context())) })
	collect := drainEvents(d)
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %v, want settled", out.Kind)
	}
	var seen int
	for _, ev := range closeThenCollect(t, d, collect) {
		if u, ok := ev.(harness.UnknownEvent); ok && u.Type == "extension_ui_request" {
			seen++
		}
	}
	if seen != 5 {
		t.Fatalf("saw %d display requests on the event stream, want 5", seen)
	}
	if log := readLog(t, logPath); strings.Contains(log, "extension_ui_response") {
		t.Fatalf("a fire-and-forget request was answered:\n%s", log)
	}
}

// TestSwarmHoldsSettledTurn pins that a turn completes only once the swarm is
// over and the session idle. Each script logs SWARM-OVER right before the
// record that may complete the turn.
func TestSwarmHoldsSettledTurn(t *testing.T) {
	t.Parallel()
	const pause, over = "sleep 300ms", "log SWARM-OVER"
	tests := []struct {
		name  string
		steps []string
	}{
		{"done while idle", heldBy(swarmWorking, pause, over, swarmDone)},
		{"stopped while idle", heldBy(swarmWorking, pause, over, swarmStopped)},
		{"status cleared while idle", heldBy(swarmWorking, pause, over, recCleared)},
		{"later settle", heldBy(swarmWorking, pause, recStart, swarmDone, recEnd, over, recSettled)},
		{"held twice", heldBy(swarmWorking, pause, recStart, recEnd, recSettled, pause, over, swarmDone)},
		{"stalled", heldBy(swarmRec("⬡ plan \x1b[33m⚠ stall: @worker-1\x1b[39m\x1b[2m · alt+t triage\x1b[22m"), pause, over, swarmDone)},
		{"stalled on a member called done", heldBy(swarmRec("⬡ plan ⚠ stall: @done"), pause, over, swarmDone)},
		{"plan id contains done", heldBy(swarmRec("⬡ get-it-done 2 working · 1 waiting"), pause, over, swarmRec("⬡ get-it-done stopped"))},
		{"plan id is stopped", heldBy(swarmRec("⬡ stopped 0 working · 3 waiting"), pause, over, swarmRec("⬡ stopped done"))},
		{"a last post starts a turn within the grace", heldBy(swarmWorking, pause, swarmDone, "sleep 20ms", recStart, "sleep 700ms", recEnd, over, recSettled)},
		{"another swarm starts within the grace", heldBy(swarmWorking, swarmDone, "sleep 20ms", swarmWorking, "sleep 700ms", over, swarmDone)},
		{"exit within the grace", heldBy(swarmWorking, pause, over, swarmDone, "exit")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, logPath := startedDriver(t, steps(tc.steps), nil)
			d.SetSwarmTiming(400*time.Millisecond, time.Minute)
			drainEvents(d)
			out := runBounded(t, d)
			if out.Kind != harness.OutcomeSettled || out.Aborted {
				t.Fatalf("outcome = %+v, want a normal settle", out)
			}
			if !strings.Contains(readLog(t, logPath), "SWARM-OVER") {
				t.Fatal("run completed while the swarm was still going")
			}
		})
	}
}

// TestHeldTurnStillEnds pins that holding a settle takes nothing away from the
// other ways a run ends.
func TestHeldTurnStillEnds(t *testing.T) {
	t.Parallel()
	forever := "sleep 1h"
	limit := `{"type":"extension_error","error":"rate limit exceeded (429)"}`
	tests := []struct {
		name   string
		steps  []string
		mutate func(*pi.Options)
		want   harness.OutcomeKind
	}{
		{"max run", heldBy(swarmWorking, forever), func(o *pi.Options) { o.MaxRun = 500 * time.Millisecond }, harness.OutcomeWatchdogKilled},
		{"swarm stops reporting", heldBy(swarmWorking, forever), func(o *pi.Options) { o.SilenceAfter = 150 * time.Millisecond }, harness.OutcomeWatchdogKilled},
		{"limit suspected", heldBy(swarmWorking, limit, limit, forever), nil, harness.OutcomeLimitSuspected},
		{"process exit", heldBy(swarmWorking, "sleep 100ms", "exit"), nil, harness.OutcomeProcessExited},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, logPath := startedDriver(t, steps(tc.steps), func(o *pi.Options) {
				o.ProbeWindow = 150 * time.Millisecond
				o.TerminateGrace = 300 * time.Millisecond
				if tc.mutate != nil {
					tc.mutate(o)
				}
			})
			d.SetSwarmTiming(100*time.Millisecond, 300*time.Millisecond)
			drainEvents(d)
			out := runBounded(t, d)
			if out.Kind != tc.want {
				t.Fatalf("outcome = %v, want %v", out.Kind, tc.want)
			}
			if strings.Contains(readLog(t, logPath), `"type":"steer"`) {
				t.Fatal("an idle session was sent a steer it can only queue")
			}
		})
	}
}

// TestHeldTurnEndsOnCancelAndClose covers the two callers' ways out.
func TestHeldTurnEndsOnCancelAndClose(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancel", "close"} {
		t.Run(how, func(t *testing.T) {
			d, logPath := startedDriver(t, steps(heldBy(swarmWorking, "log HELD", "sleep 1h")), func(o *pi.Options) {
				o.TerminateGrace = 300 * time.Millisecond
			})
			drainEvents(d)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type result struct {
				out harness.Outcome
				err error
			}
			done := make(chan result, 1)
			go func() {
				out, err := d.Run(ctx, "go")
				done <- result{out, err}
			}()
			waitFor(t, "held turn", func() bool { return strings.Contains(readLog(t, logPath), "HELD") })
			select {
			case r := <-done:
				t.Fatalf("run ended while the swarm was going: %+v", r)
			case <-time.After(200 * time.Millisecond):
			}
			if how == "cancel" {
				cancel()
			} else if err := d.Close(t.Context()); err != nil {
				t.Fatalf("close: %v", err)
			}
			select {
			case r := <-done:
				if how == "cancel" && !errors.Is(r.err, context.Canceled) {
					t.Fatalf("err = %v, want context canceled", r.err)
				}
				if how == "close" && r.out.Kind != harness.OutcomeProcessExited {
					t.Fatalf("outcome = %v, want process_exited", r.out.Kind)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("held run did not end")
			}
		})
	}
}

// TestQuietSwarmIsNotAStall pins that a held turn is neither probed nor killed
// between two status updates when SilenceAfter is shorter than pi-swarm's
// update interval.
func TestQuietSwarmIsNotAStall(t *testing.T) {
	t.Parallel()
	d, logPath := startedDriver(t, steps(heldBy(swarmWorking, "sleep 900ms", "log SWARM-OVER", swarmDone)), func(o *pi.Options) {
		o.SilenceAfter = 120 * time.Millisecond
		o.ProbeWindow = 120 * time.Millisecond
	})
	d.SetSwarmTiming(20*time.Millisecond, time.Minute)
	drainEvents(d)
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %v, want settled", out.Kind)
	}
	log := readLog(t, logPath)
	if !strings.Contains(log, "SWARM-OVER") {
		t.Fatal("run completed while the swarm was still going")
	}
	if strings.Contains(log, `"type":"steer"`) {
		t.Fatal("a quiet swarm must not be probed")
	}
}

// TestSwarmStateAcrossRuns pins what carries over to the next Run: the swarm of
// a live process does, that of a replaced process does not.
func TestSwarmStateAcrossRuns(t *testing.T) {
	t.Parallel()
	first := []string{recStart, swarmWorking, "log RUNNING", `await "type":"abort"`, recEnd, recAborted}
	// abortFirst ends the first run and leaves its swarm going.
	abortFirst := func(t *testing.T, d *pi.Driver, logPath string) {
		t.Helper()
		out := runAborting(t, d, logPath, "RUNNING")
		if out.Kind != harness.OutcomeSettled || !out.Aborted {
			t.Fatalf("first outcome = %+v, want an aborted settle", out)
		}
	}
	t.Run("same process", func(t *testing.T) {
		d, logPath := startedDriver(t, steps(first, []string{recStart, recEnd, recSettled, "sleep 300ms", "log SWARM-OVER", swarmDone}), nil)
		d.SetSwarmTiming(20*time.Millisecond, time.Minute)
		drainEvents(d)
		abortFirst(t, d, logPath)
		if out := runBounded(t, d); out.Kind != harness.OutcomeSettled || out.Aborted {
			t.Fatalf("second outcome = %+v, want a normal settle", out)
		}
		if !strings.Contains(readLog(t, logPath), "SWARM-OVER") {
			t.Fatal("the second run ignored the swarm that was still going")
		}
	})
	t.Run("resumed process", func(t *testing.T) {
		d, logPath := startedDriver(t, steps(first, []string{recStart, recEnd, recSettled}), nil)
		drainEvents(d)
		abortFirst(t, d, logPath)
		if err := d.Resume(t.Context(), "next"); err != nil {
			t.Fatal(err)
		}
		if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
			t.Fatalf("outcome after resume = %v, want settled", out.Kind)
		}
	})
}

// runAborting runs one prompt and calls Driver.Abort once the fake has logged
// marker.
func runAborting(t *testing.T, d *pi.Driver, logPath, marker string) harness.Outcome {
	t.Helper()
	aborted := make(chan error, 1)
	go func() {
		for !strings.Contains(readLog(t, logPath), marker) {
			time.Sleep(5 * time.Millisecond)
		}
		// Let the driver read what the fake wrote before the marker.
		time.Sleep(100 * time.Millisecond)
		aborted <- d.Abort(t.Context())
	}()
	out := runBounded(t, d)
	if err := <-aborted; err != nil {
		t.Fatalf("abort: %v", err)
	}
	return out
}

// TestExtensionAbortHoldsLiveSwarm pins that an abort lambe did not ask for is
// held like a normal settle, and that the outcome reports the last settle.
func TestExtensionAbortHoldsLiveSwarm(t *testing.T) {
	t.Parallel()
	selfAbort := []string{recStart, swarmWorking, recEnd, recAborted, "sleep 300ms"}
	tests := []struct {
		name        string
		rest        []string
		wantAborted bool
	}{
		{"swarm ends while idle", []string{"log SWARM-OVER", swarmDone}, true},
		{"a normal settle follows", []string{recStart, recEnd, recSettled, "sleep 300ms", "log SWARM-OVER", swarmDone}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, logPath := startedDriver(t, steps(append(append([]string{}, selfAbort...), tc.rest...)), nil)
			d.SetSwarmTiming(20*time.Millisecond, time.Minute)
			drainEvents(d)
			out := runBounded(t, d)
			if out.Kind != harness.OutcomeSettled || out.Aborted != tc.wantAborted {
				t.Fatalf("outcome = %+v, want settled with Aborted=%t", out, tc.wantAborted)
			}
			if !strings.Contains(readLog(t, logPath), "SWARM-OVER") {
				t.Fatal("the coordinator's own abort ended the run while the swarm was going")
			}
		})
	}
}

// TestDriverAbortEndsLiveSwarmRun pins that lambe's abort ends the run whether
// the coordinator is working or already idle, where Pi settles no more.
func TestDriverAbortEndsLiveSwarmRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		steps []string
	}{
		{"while working", []string{recStart, swarmWorking, "log READY", `await "type":"abort"`, recEnd, recAborted, "sleep 1h"}},
		{"while held and idle", heldBy(swarmWorking, "log READY", "sleep 1h")},
		{"while held after a self-abort", []string{recStart, swarmWorking, recEnd, recAborted, "log READY", "sleep 1h"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, logPath := startedDriver(t, steps(tc.steps), nil)
			drainEvents(d)
			out := runAborting(t, d, logPath, "READY")
			if out.Kind != harness.OutcomeSettled || !out.Aborted {
				t.Fatalf("outcome = %+v, want an aborted settle", out)
			}
		})
	}
}

// TestDriverAbortDoesNotLeakIntoNextRun pins that a requested abort belongs to
// its turn: the next run holds a self-abort again.
func TestDriverAbortDoesNotLeakIntoNextRun(t *testing.T) {
	t.Parallel()
	d, logPath := startedDriver(t, steps(
		heldBy(swarmWorking, "log READY"),
		[]string{recStart, recEnd, recAborted, "sleep 300ms", "log SWARM-OVER", swarmDone},
	), nil)
	d.SetSwarmTiming(20*time.Millisecond, time.Minute)
	drainEvents(d)
	if out := runAborting(t, d, logPath, "READY"); !out.Aborted {
		t.Fatalf("first outcome = %+v, want aborted", out)
	}
	if out := runBounded(t, d); out.Kind != harness.OutcomeSettled {
		t.Fatalf("second outcome = %v, want settled", out.Kind)
	}
	if !strings.Contains(readLog(t, logPath), "SWARM-OVER") {
		t.Fatal("the first run's abort ended the second run")
	}
}

// TestAbortedSettleWithoutSwarmEndsRun pins that nothing is held when no swarm
// is live, whoever aborted.
func TestAbortedSettleWithoutSwarmEndsRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		steps []string
	}{
		{"never had a swarm", []string{recStart, recEnd, recAborted, "sleep 1h"}},
		{"swarm already over", []string{recStart, swarmWorking, swarmDone, recEnd, recAborted, "sleep 1h"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, _ := startedDriver(t, steps(tc.steps), nil)
			drainEvents(d)
			if out := runBounded(t, d); out.Kind != harness.OutcomeSettled || !out.Aborted {
				t.Fatalf("outcome = %+v, want an aborted settle", out)
			}
		})
	}
}
