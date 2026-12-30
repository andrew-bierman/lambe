// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

func fakeOptions(t *testing.T, mode string) Options {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		Argv: []string{bin, "-test.run=^TestProtocolChild$"}, Dir: t.TempDir(),
		Env:         append(os.Environ(), "LAMBE_APPSERVER_TEST="+mode, "GORACE=atexit_sleep_ms=0"),
		ReadTimeout: 2 * time.Second, SilenceAfter: 2 * time.Second,
	}
}

func fakeDriver(t *testing.T, opts Options) *Driver {
	t.Helper()
	d, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := d.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return d
}

func TestRunCompletesOnlyMatchingTurn(t *testing.T) {
	t.Parallel()
	opts := fakeOptions(t, "completed")
	var pgid int
	opts.Persist = func(p int, _ string) error {
		pgid = p
		return nil
	}
	d := fakeDriver(t, opts)
	for i := 1; i <= 2; i++ {
		out, err := d.Run(t.Context(), "do the work")
		if err != nil || out.Kind != harness.OutcomeSettled || out.Stats == nil || out.Stats.SessionID != "new-thread" || out.Stats.OutputTokens != 23 {
			t.Fatalf("turn %d: %+v, %v", i, out, err)
		}
		assistant := ""
		var started harness.TurnStartedEvent
		var usage harness.TokenUsageEvent
		for len(d.Events()) > 0 {
			switch event := (<-d.Events()).(type) {
			case harness.MessageCompletedEvent:
				assistant = event.Text
			case harness.TurnStartedEvent:
				started = event
			case harness.TokenUsageEvent:
				usage = event
			}
		}
		if assistant != "finished" {
			t.Errorf("turn %d assistant = %q", i, assistant)
		}
		turnID := fmt.Sprintf("turn-%d", i)
		wantSession := "new-thread-" + turnID
		if started.SessionID != wantSession || started.ThreadID != "new-thread" || started.TurnID != turnID || started.PGID != pgid {
			t.Errorf("started event = %+v", started)
		}
		if got := usage.Stats; got.TurnSessionID() != wantSession || got.OutputTokens != 23 {
			t.Errorf("usage event = %+v", got)
		}
		if out.Stats.TurnID != turnID || out.Stats.TurnSessionID() != wantSession {
			t.Errorf("outcome turn identity = %+v", out.Stats)
		}
	}
	if pgid <= 0 || !proc.GroupAlive(pgid) {
		t.Fatalf("turns did not reuse a persisted process group: %d", pgid)
	}
}

func TestPolicyOverridesFollowWireSchema(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"policy-override", "thread-policy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			opts := fakeOptions(t, mode)
			opts.ThreadSandbox = "read-only"
			opts.ApprovalPolicy = json.RawMessage(fixtureGranularApproval)
			if mode == "policy-override" {
				opts.TurnSandboxPolicy = json.RawMessage(fixtureReadOnlySandbox)
			}
			d := fakeDriver(t, opts)
			if out, err := d.Run(t.Context(), "do the work"); err != nil || out.Kind != harness.OutcomeSettled {
				t.Fatalf("turn = %+v, %v", out, err)
			}
		})
	}
}

const (
	fixtureGranularApproval = `{"granular":{"mcp_elicitations":false,"rules":false,"sandbox_approval":true}}`
	fixtureReadOnlySandbox  = `{"type":"readOnly","networkAccess":false}`
)

func TestResumeUsesExistingThread(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, fakeOptions(t, "resume"))
	if err := d.Resume(t.Context(), "saved-thread"); err != nil {
		t.Fatal(err)
	}
	if stats, err := d.SessionStats(t.Context()); err != nil || stats.SessionID != "saved-thread" {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
}

func TestProviderLimitDefersWithTheRelevantReset(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode      string
		wantReset bool
	}{
		{"rate-limit", true},
		{"usage-limit", false},
		{"http-limit", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			d := fakeDriver(t, fakeOptions(t, tc.mode))
			out, err := d.Run(t.Context(), "do the work")
			if err != nil || out.Kind != harness.OutcomeLimitSuspected || out.AttemptConsumed ||
				!out.Retryable || out.Confidence != 1 || !d.Capabilities().LimitSignal {
				t.Fatalf("unexpected rate-limit outcome: %+v, %v", out, err)
			}
			var account harness.RateLimitSnapshot
			for len(d.Events()) > 0 {
				if ev, ok := (<-d.Events()).(harness.RateLimitsEvent); ok && ev.Snapshot.ID == "codex" {
					account = ev.Snapshot
				}
			}
			if tc.wantReset {
				if account.Primary == nil || account.Secondary == nil {
					t.Fatalf("missing account rate windows: %+v", account)
				}
				if account.Primary.UsedPercent != 100 || account.Primary.Duration != 5*time.Hour ||
					!out.WakeAt.Equal(account.Secondary.ResetsAt) || !out.WakeAt.After(time.Now()) {
					t.Errorf("wake at %s and account windows %+v %+v", out.WakeAt, account.Primary, account.Secondary)
				}
			} else if !out.WakeAt.IsZero() {
				t.Errorf("inferred reset time without account evidence: %s", out.WakeAt)
			}
		})
	}
}

func TestProviderOutage(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]harness.OutcomeKind{
		`"serverOverloaded"`:    harness.OutcomeProviderDown,
		`"internalServerError"`: harness.OutcomeProviderDown,
		`{"responseTooManyFailedAttempts":{"httpStatusCode":503}}`:  harness.OutcomeProviderDown,
		`{"httpConnectionFailed":{"httpStatusCode":null}}`:          harness.OutcomeProviderDown,
		`{"responseStreamConnectionFailed":{"httpStatusCode":401}}`: harness.OutcomeFailed,
		`"badRequest"`: harness.OutcomeFailed,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			out, _ := fakeDriver(t, fakeOptions(t, "error-info:"+code)).Run(t.Context(), "do the work")
			if out.Kind != want || out.AttemptConsumed != (want == harness.OutcomeFailed) || !out.Retryable {
				t.Fatalf("outcome = %+v, want %v", out, want)
			}
		})
	}
}

func TestFailedTurns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode string
		kind harness.OutcomeKind
		err  string
	}{
		{"failed", harness.OutcomeFailed, "turn failed: broken model"},
		{"input", harness.OutcomeFailed, "cannot provide interactive input"},
		{"malformed", harness.OutcomeProcessExited, "invalid Codex app-server frame"},
		{"readtimeout", harness.OutcomeFailed, "read turn/start: context deadline exceeded"},
		{"silent", harness.OutcomeWatchdogKilled, "silence timeout"},
		{"transport-silent", harness.OutcomeWatchdogKilled, "transport silence timeout"},
		{"deadline", harness.OutcomeWatchdogKilled, "deadline timeout"},
		{"unscoped", harness.OutcomeWatchdogKilled, "silence timeout"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			opts := fakeOptions(t, tc.mode)
			if tc.mode == "silent" || tc.mode == "unscoped" {
				opts.SilenceAfter = 50 * time.Millisecond
			}
			if tc.mode == "transport-silent" {
				opts.SilenceAfter = -1
				opts.TurnSilenceAfter = 50 * time.Millisecond
			}
			if tc.mode == "deadline" {
				opts.SilenceAfter = -1
				opts.MaxRun = 50 * time.Millisecond
			}
			d := fakeDriver(t, opts)
			out, _ := d.Run(t.Context(), "do the work")
			if out.Kind != tc.kind || out.Err == nil || !strings.Contains(out.Err.Error(), tc.err) {
				t.Errorf("outcome = %+v, want %s and %q", out, tc.kind, tc.err)
			}
		})
	}
}

// TestWatchdogLetsServerStopItsTools pins that an expired turn gets the orderly
// shutdown, not a bare SIGKILL: tools run in their own process groups, so only
// the app-server itself can stop them.
func TestWatchdogLetsServerStopItsTools(t *testing.T) {
	t.Parallel()
	opts := fakeOptions(t, "silent-tool")
	pidFile := filepath.Join(t.TempDir(), "tool")
	opts.Env = append(opts.Env, "LAMBE_APPSERVER_TOOL="+pidFile)
	opts.SilenceAfter = time.Second
	d := fakeDriver(t, opts)
	out, _ := d.Run(t.Context(), "do the work")
	if out.Kind != harness.OutcomeWatchdogKilled {
		t.Fatalf("outcome = %+v, want watchdog_killed", out)
	}
	raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: test-owned temp file
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil || pid <= 1 {
		t.Fatalf("tool pid %q: %v", raw, err)
	}
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); proc.GroupAlive(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = proc.Kill(pid, syscall.SIGKILL)
			t.Fatal("tool process group outlived its app-server")
		}
	}
}

func TestTransportTurnTimeoutResetsOnUnscopedFrames(t *testing.T) {
	t.Parallel()
	opts := fakeOptions(t, "transport-active")
	opts.SilenceAfter = -1
	opts.TurnSilenceAfter = 300 * time.Millisecond
	d := fakeDriver(t, opts)
	started := time.Now()
	out, err := d.Run(t.Context(), "do the work")
	if err != nil || out.Kind != harness.OutcomeSettled || time.Since(started) <= opts.TurnSilenceAfter {
		t.Errorf("transport timed out despite valid frames: %+v, %v", out, err)
	}
}

func TestCancellationInterruptsAndStopsGroup(t *testing.T) {
	t.Parallel()
	opts := fakeOptions(t, "cancel")
	var diagnostics bytes.Buffer
	opts.Stderr = &diagnostics
	var pgid int
	opts.Persist = func(p int, _ string) error {
		pgid = p
		return nil
	}
	d := fakeDriver(t, opts)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := d.Run(ctx, "do the work")
		result <- err
	}()
	for {
		select {
		case event := <-d.Events():
			if unknown, ok := event.(harness.UnknownEvent); ok && unknown.Type == "test/ready" {
				cancel()
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatalf("Run = %v", err)
				}
				if !strings.Contains(diagnostics.String(), "interrupted turn-1") {
					t.Fatal("server did not receive turn/interrupt")
				}
				if pgid < 1 || proc.GroupAlive(pgid) {
					t.Fatalf("process group did not stop after cancellation: %d", pgid)
				}
				return
			}
		case err := <-result:
			t.Fatalf("Run exited before cancellation: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("server did not announce a ready turn")
		}
	}
}

func TestCloseCancelsStartupAndIsIdempotent(t *testing.T) {
	t.Parallel()
	opts := fakeOptions(t, "handshakehang")
	opts.ReadTimeout = 15 * time.Second
	started := make(chan struct{})
	opts.Persist = func(_ int, _ string) error {
		close(started)
		return nil
	}
	d := fakeDriver(t, opts)
	startResult := make(chan error, 1)
	go func() { startResult <- d.Start(t.Context()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("process did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := d.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-startResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("startup = %v; expected cancellation", err)
	}
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, open := <-d.Events(); open {
		t.Fatal("driver left event stream open")
	}
}

func TestPromptSteersAnActiveTurn(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, fakeOptions(t, "steer"))
	if err := d.Prompt(t.Context(), "do the work"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(t.Context(), "new instruction"); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-d.Events():
			if _, ok := ev.(harness.AgentSettledEvent); ok {
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("steered turn did not settle")
		}
	}
}

func TestProtocolChild(t *testing.T) {
	mode := os.Getenv("LAMBE_APPSERVER_TEST")
	if mode == "" {
		t.Skip("subprocess fixture")
	}
	if err := protocolChild(mode); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func protocolChild(mode string) error {
	scanner := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	read := func() (frame, error) {
		var message frame
		if !scanner.Scan() {
			return message, errors.New("expected another client message")
		}
		err := json.Unmarshal(scanner.Bytes(), &message)
		return message, err
	}
	send := func(id json.RawMessage, method string, value string) error {
		msg := frame{ID: id, Method: method}
		if method == "" {
			msg.Result = json.RawMessage(value)
		} else {
			msg.Params = json.RawMessage(value)
		}
		return out.Encode(msg)
	}
	init, err := read()
	if err != nil || init.Method != "initialize" || !bytes.Contains(init.Params, []byte(`"clientInfo":{`)) {
		return errors.New("invalid initialize request")
	}
	if mode == "handshakehang" {
		for scanner.Scan() {
		}
		return scanner.Err()
	}
	if err := send(init.ID, "", `{"userAgent":"fake"}`); err != nil {
		return err
	}
	initialized, err := read()
	if err != nil || initialized.Method != "initialized" || len(initialized.ID) != 0 {
		return errors.New("invalid initialized notification")
	}
	thread, err := read()
	if err != nil {
		return err
	}
	var params startThreadParams
	if err := json.Unmarshal(thread.Params, &params); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	wantApproval, wantThreadSandbox := `"never"`, "workspace-write"
	if mode == "policy-override" || mode == "thread-policy" {
		wantApproval, wantThreadSandbox = fixtureGranularApproval, "read-only"
	}
	if string(params.ApprovalPolicy) != wantApproval || params.Sandbox != wantThreadSandbox || !strings.HasSuffix(cwd, params.CWD) {
		return fmt.Errorf("invalid thread policy or cwd: %+v; process in %s", params, cwd)
	}
	threadID := "new-thread"
	if mode == "resume" {
		if thread.Method != "thread/resume" || params.ThreadID != "saved-thread" {
			return fmt.Errorf("expected thread/resume: %+v", thread)
		}
		threadID = "saved-thread"
	} else if thread.Method != "thread/start" || params.ThreadID != "" {
		return fmt.Errorf("expected thread/start: %+v", thread)
	}
	if err := send(thread.ID, "", fmt.Sprintf(`{"thread":{"id":%q}}`, threadID)); err != nil {
		return err
	}

	for ordinal := 1; scanner.Scan(); ordinal++ {
		var start frame
		if err := json.Unmarshal(scanner.Bytes(), &start); err != nil {
			return err
		}
		var args startTurnParams
		if err := json.Unmarshal(start.Params, &args); err != nil || start.Method != "turn/start" || args.ThreadID != threadID ||
			args.CWD != params.CWD || string(args.ApprovalPolicy) != wantApproval || len(args.Input) != 1 ||
			args.Input[0].Text != "do the work" || args.Input[0].Type != "text" || !bytes.Contains(start.Params, []byte(`"text_elements":[]`)) {
			return fmt.Errorf("invalid turn/start: %s", start.Params)
		}
		switch mode {
		case "policy-override":
			if string(args.Sandbox) != fixtureReadOnlySandbox {
				return fmt.Errorf("invalid turn sandbox override: %s", args.Sandbox)
			}
		case "thread-policy":
			if len(args.Sandbox) != 0 {
				return fmt.Errorf("turn unexpectedly overrides thread sandbox: %s", args.Sandbox)
			}
		default:
			var sandbox workspaceSandbox
			if err := json.Unmarshal(args.Sandbox, &sandbox); err != nil || sandbox.Type != "workspaceWrite" ||
				len(sandbox.WritableRoots) != 1 || sandbox.WritableRoots[0] != params.CWD ||
				!sandbox.ExcludeSlashTmp || !sandbox.ExcludeTmpdirEnvVar {
				return fmt.Errorf("invalid default turn sandbox: %s", args.Sandbox)
			}
		}
		turnID := fmt.Sprintf("turn-%d", ordinal)
		if mode == "malformed" {
			_, err := fmt.Fprintln(os.Stdout, "not JSON")
			return err
		}
		if mode == "readtimeout" {
			for scanner.Scan() {
			}
			return scanner.Err()
		}
		if err := send(nil, "turn/completed", fmt.Sprintf(`{"threadId":"unrelated","turn":{"id":%q,"status":"completed"}}`, turnID)); err != nil {
			return err
		}
		if err := send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":"late-turn","status":"completed"}}`, threadID)); err != nil {
			return err
		}
		if err := send(json.RawMessage(`"stale-input"`), "item/tool/requestUserInput", fmt.Sprintf(`{"threadId":%q,"turnId":"late-turn"}`, threadID)); err != nil {
			return err
		}
		rejection, err := read()
		if err != nil || rejection.Error == nil || string(rejection.ID) != `"stale-input"` {
			return errors.New("stale input request missing rejection")
		}
		if err := send(start.ID, "", fmt.Sprintf(`{"turn":{"id":%q,"status":"inProgress"}}`, turnID)); err != nil {
			return err
		}
		if mode == "transport-active" {
			for range 6 {
				time.Sleep(75 * time.Millisecond)
				if err := send(nil, "account/rateLimits/updated", `{"rateLimits":{}}`); err != nil {
					return err
				}
			}
			return send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"completed"}}`, threadID, turnID))
		}
		if mode == "unscoped" {
			for range 70 {
				if err := send(nil, "account/rateLimits/updated", `{}`); err != nil {
					return err
				}
				time.Sleep(15 * time.Millisecond)
			}
			continue
		}
		if mode == "silent-tool" {
			// A tool in its own process group: only this process can stop it.
			tool := exec.Command("sleep", "30")
			proc.PrepareGroup(tool)
			if err := tool.Start(); err != nil {
				return err
			}
			if err := os.WriteFile(os.Getenv("LAMBE_APPSERVER_TOOL"), []byte(strconv.Itoa(tool.Process.Pid)), 0o600); err != nil { //nolint:gosec // G703: test-owned path from the test environment
				return err
			}
			for scanner.Scan() {
			}
			_ = tool.Process.Kill()
			return tool.Wait()
		}
		if mode == "silent" || mode == "deadline" || mode == "transport-silent" {
			continue
		}
		if mode == "steer" {
			steer, err := read()
			var args steerParams
			if err != nil || steer.Method != "turn/steer" || json.Unmarshal(steer.Params, &args) != nil ||
				args.ThreadID != threadID || args.ExpectedTurnID != turnID || len(args.Input) != 1 || args.Input[0].Text != "new instruction" {
				return fmt.Errorf("invalid turn/steer: %s", steer.Params)
			}
			if err := send(steer.ID, "", fmt.Sprintf(`{"turnId":%q}`, turnID)); err != nil {
				return err
			}
			return send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"completed"}}`, threadID, turnID))
		}
		if mode == "cancel" {
			if err := send(nil, "test/ready", fmt.Sprintf(`{"threadId":%q,"turnId":%q}`, threadID, turnID)); err != nil {
				return err
			}
			interrupt, err := read()
			if err != nil || interrupt.Method != "turn/interrupt" {
				return errors.New("expected turn interrupt")
			}
			var identity turnIdentity
			if err := json.Unmarshal(interrupt.Params, &identity); err != nil || identity.ThreadID != threadID || identity.TurnID != turnID {
				return fmt.Errorf("invalid interrupt: %s", interrupt.Params)
			}
			_, _ = fmt.Fprintln(os.Stderr, "interrupted", identity.TurnID)
			return send(interrupt.ID, "", `{}`)
		}
		if mode == "input" {
			if err := send(json.RawMessage(`"input"`), "item/tool/requestUserInput", fmt.Sprintf(`{"threadId":%q,"turnId":%q}`, threadID, turnID)); err != nil {
				return err
			}
			reply, err := read()
			if err != nil || reply.Error == nil || string(reply.ID) != `"input"` {
				return errors.New("input request missing rejection")
			}
			continue
		}
		if code, ok := strings.CutPrefix(mode, "error-info:"); ok {
			return send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"failed","error":{"message":"model request failed","codexErrorInfo":%s}}}`, threadID, turnID, code))
		}
		if strings.HasSuffix(mode, "-limit") {
			code := `"usageLimitExceeded"`
			switch mode {
			case "rate-limit":
				code = `"rateLimitExceeded"`
				now := time.Now().Unix()
				account := fmt.Sprintf(`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":%d},"secondary":{"usedPercent":100,"resetsAt":%d}}}`, now+60, now+120)
				if err := send(nil, "account/rateLimits/updated", account); err != nil {
					return err
				}
				unrelated := fmt.Sprintf(`{"rateLimits":{"limitId":"other-model","primary":{"usedPercent":100,"resetsAt":%d}}}`, now+86400)
				if err := send(nil, "account/rateLimits/updated", unrelated); err != nil {
					return err
				}
			case "http-limit":
				code = `{"responseTooManyFailedAttempts":{"httpStatusCode":429}}`
			}
			return send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"failed","error":{"message":"provider throttled","codexErrorInfo":%s}}}`, threadID, turnID, code))
		}
		if mode == "failed" {
			return send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"failed","error":{"message":"broken model"}}}`, threadID, turnID))
		}

		if err := send(json.RawMessage(`"approval"`), "item/commandExecution/requestApproval", `{}`); err != nil {
			return err
		}
		approval, err := read()
		if err != nil || string(approval.ID) != `"approval"` || string(approval.Result) != `{"decision":"decline"}` {
			return errors.New("approval request missing denial")
		}
		if err := send(json.RawMessage(`101`), "item/tool/call", `{}`); err != nil {
			return err
		}
		dynamic, err := read()
		if err != nil || string(dynamic.ID) != `101` || !bytes.Contains(dynamic.Result, []byte(`"success":false`)) {
			return errors.New("unsupported tool request missing failure result")
		}
		if err := send(nil, "item/completed", fmt.Sprintf(`{"threadId":%q,"turnId":%q,"item":{"type":"agentMessage","text":"finished"}}`, threadID, turnID)); err != nil {
			return err
		}
		if err := send(nil, "thread/tokenUsage/updated", fmt.Sprintf(`{"threadId":%q,"turnId":%q,"tokenUsage":{"total":{"outputTokens":23}}}`, threadID, turnID)); err != nil {
			return err
		}
		if err := send(nil, "turn/completed", fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"completed"}}`, threadID, turnID)); err != nil {
			return err
		}
	}
	return scanner.Err()
}
