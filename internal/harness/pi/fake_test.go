package pi_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// Fake-agent re-exec plumbing: the test binary re-execs as a scripted Pi
// when the behavior env var is set, mirroring internal/testchild's re-exec
// approach but speaking the Pi RPC protocol (commands on stdin, responses
// and events on stdout). Every received line and the argv are appended to
// a log file so tests can assert exactly which commands were sent.
const (
	fakeEnv    = "LAMBE_TEST_PI_FAKE"
	fakeLogEnv = "LAMBE_TEST_PI_FAKE_LOG"
)

// Fake script names.
const (
	scriptHappy      = "happy"
	scriptRetried    = "retried"
	scriptStreaming  = "streaming"
	scriptLimit      = "limit"
	scriptSilentAck  = "silent-after-ack"
	scriptSlowAck    = "slow-ack"
	scriptSettleExit = "settle-exit"
	scriptGrandkid   = "grandchild"
	scriptGrandSleep = "grandchild-sleep"
	// scriptProbeThenChatter is silent after the prompt ack, then emits
	// events forever (never settling) once the steer probe arrives.
	scriptProbeThenChatter = "probe-then-chatter"
	// scriptQuietTool starts a tool execution, stays silent past the silence
	// window while the tool "runs", then ends the tool and settles.
	scriptQuietTool = "quiet-tool"
	// scriptRefuse answers prompt, steer, and abort with success:false.
	scriptRefuse = "refuse"
	// scriptMalformed emits garbage frames (invalid JSON, wrong shapes, an
	// uncorrelated response) before a normal settled turn.
	scriptMalformed = "malformed"
	// scriptChatter acks the prompt and then emits events without pause until
	// killed, so Close races an active emitter.
	scriptChatter = "chatter"
	// scriptFlood is scriptChatter without any pause.
	scriptFlood = "flood"
	// scriptStatsBurst settles, then writes more events than the client
	// buffers ahead of its answer to get_session_stats.
	scriptStatsBurst = "stats-burst"
	// scriptDeaf stops reading stdin after the get_state handshake.
	scriptDeaf = "deaf"
	// scriptGarbage prints lines that are not JSON until killed.
	scriptGarbage = "garbage"
	// scriptBacklogExit writes more events than the driver's event stream
	// buffers, settles, and exits at once.
	scriptBacklogExit = "backlog-exit"
	// scriptPromptExit exits with status 3 instead of answering the prompt.
	scriptPromptExit = "prompt-exit"
	// stepsPrefix marks a script given as steps; see runSteps.
	stepsPrefix = "steps:"
	// quietToolRuntime is how long the fake tool runs without any output.
	quietToolRuntime = 1200 * time.Millisecond
)

var scriptCalls atomic.Int32

// TestMain re-execs as the fake Pi when the behavior env var is set.
func TestMain(m *testing.M) {
	if script := os.Getenv(fakeEnv); script != "" {
		if script == scriptGrandSleep {
			blockForever()
		}
		runFake(script)
		os.Exit(0)
	}
	// Driver.runKill is fire-and-forget: it runs the group kill ladder on its
	// own goroutine, bounded by TerminateGrace and DefaultCallTimeout, so a
	// test that ends right after a watchdog kill can still see it winding down.
	goleak.VerifyTestMain(m, goleak.IgnoreAnyFunction("github.com/andrew-bierman/lambe/internal/harness/pi.(*Driver).runKill"))
}

// blockForever sleeps forever; a plain select{} would trip the runtime
// deadlock detector in a process with no other runnable goroutines.
func blockForever() {
	for {
		time.Sleep(time.Hour)
	}
}

// fakeLog appends one line to the log file when configured.
func fakeLog(format string, args ...any) {
	path := os.Getenv(fakeLogEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // G304: test-owned log path.
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, format+"\n", args...)
}

// sessionIDFromArgs extracts the --session-id value from the fake's argv.
func sessionIDFromArgs() string {
	args := os.Args
	for i := range len(args) - 1 {
		if args[i] == "--session-id" {
			return args[i+1]
		}
	}
	return "fake-session"
}

// runFake speaks just enough of the Pi RPC protocol to exercise the
// driver: get_state, get_session_stats, prompt, steer, follow_up, abort,
// and per-script event sequences.
func runFake(script string) {
	fakeLog("argv %s", strings.Join(os.Args, " "))
	sid := sessionIDFromArgs()
	stepped := strings.HasPrefix(script, stepsPrefix)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		var cmd struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			continue
		}
		fakeLog("recv %s", line)
		if script == scriptRefuse && (cmd.Type == "prompt" || cmd.Type == "steer" || cmd.Type == "abort") {
			respond(cmd.ID, false, "refused: "+cmd.Type, nil)
			continue
		}
		switch cmd.Type {
		case "get_state":
			respond(cmd.ID, true, "", map[string]any{
				"isStreaming":         script == scriptStreaming,
				"sessionId":           sid,
				"sessionFile":         "/sessions/" + sid + ".jsonl",
				"pendingMessageCount": 0,
			})
			if script == scriptDeaf {
				blockForever()
			}
		case "get_session_stats":
			if script == scriptStatsBurst {
				for range 600 {
					event("message_update", nil)
				}
			}
			if stepped {
				// Steps test the driver's own idea of the session id.
				respond(cmd.ID, true, "", map[string]any{"tokens": map[string]any{"total": 1}})
				continue
			}
			respond(cmd.ID, true, "", map[string]any{
				"sessionId":   sid,
				"sessionFile": "/sessions/" + sid + ".jsonl",
				"tokens": map[string]any{
					"input": 120, "output": 34, "cacheRead": 0, "cacheWrite": 0, "total": 154,
				},
				"cost": 0.012,
				"contextUsage": map[string]any{
					"tokens": 50000, "contextWindow": 200000, "percent": 25.0,
				},
			})
		case "prompt":
			if script == scriptStreaming {
				// A prompt during streaming without streamingBehavior is
				// a protocol error; the driver must have sent steer.
				fakeLog("PROTOCOL-VIOLATION prompt-during-streaming")
				respond(cmd.ID, false, "agent is streaming: prompt requires streamingBehavior", nil)
				continue
			}
			if script == scriptPromptExit {
				os.Exit(3)
			}
			if script == scriptSlowAck {
				// Hold the prompt call in flight long enough for the
				// watchdog ladder to fire underneath it.
				time.Sleep(700 * time.Millisecond)
			}
			respond(cmd.ID, true, "", map[string]any{"disposition": "started"})
			if stepped {
				go runSteps(strings.TrimPrefix(script, stepsPrefix))
				continue
			}
			go scriptEvents(script)
		case "steer", "follow_up":
			respond(cmd.ID, true, "", map[string]any{"disposition": "queued"})
			if !stepped {
				go scriptEvents(script)
			}
		case "extension_ui_response":
			// Pi never acknowledges these.
		case "abort":
			respond(cmd.ID, true, "", nil)
		default:
			respond(cmd.ID, false, "unknown command "+cmd.Type, nil)
		}
	}
}

// respond writes one command response record.
func respond(id string, success bool, errMsg string, data any) {
	rec := map[string]any{
		"id":      id,
		"type":    "response",
		"success": success,
	}
	if data != nil {
		rec["data"] = data
	}
	if errMsg != "" {
		rec["error"] = errMsg
	}
	writeRecord(rec)
}

// event writes one session event record.
func event(typ string, fields map[string]any) {
	rec := map[string]any{"type": typ}
	for k, v := range fields {
		rec[k] = v
	}
	writeRecord(rec)
}

// writeRecord marshals and writes one LF-terminated JSON record.
func writeRecord(rec map[string]any) {
	b, err := json.Marshal(rec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake pi: marshal: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("%s\n", b)
}

// scriptEvents emits the scripted event sequence for one accepted prompt.
func scriptEvents(script string) {
	switch script {
	case scriptHappy, scriptStreaming, scriptStatsBurst, scriptSlowAck:
		event("agent_start", nil)
		event("message_end", map[string]any{
			"message": map[string]any{
				"role":       "assistant",
				"content":    []map[string]any{{"type": "text", "text": "ready"}},
				"stopReason": "stop",
			},
		})
		event("agent_end", map[string]any{"willRetry": false})
		event("agent_settled", map[string]any{"aborted": false})
	case scriptRetried:
		event("agent_start", nil)
		event("auto_retry_start", map[string]any{
			"attempt": 1, "maxAttempts": 3, "delayMs": 1000, "errorMessage": "529 overloaded",
		})
		event("agent_end", map[string]any{"willRetry": true})
		// The gap before the retry makes a driver that mistakes
		// agent_end for completion observably early.
		time.Sleep(250 * time.Millisecond)
		event("agent_start", nil)
		event("agent_end", map[string]any{"willRetry": false})
		event("agent_settled", map[string]any{"aborted": false})
	case scriptLimit:
		for range 3 {
			event("auto_retry_start", map[string]any{
				"attempt": 1, "maxAttempts": 3, "delayMs": 5000,
				"errorMessage": "rate limit exceeded (HTTP 429): usage limit reached",
			})
		}
		blockForever()
	case scriptProbeThenChatter:
		if scriptCalls.Add(1) == 1 {
			blockForever()
		}
		for {
			event("agent_start", nil)
			time.Sleep(40 * time.Millisecond)
		}
	case scriptQuietTool:
		event("agent_start", nil)
		event("tool_execution_start", map[string]any{"toolCallId": "t1", "toolName": "bash"})
		time.Sleep(quietToolRuntime)
		event("tool_execution_end", map[string]any{"toolCallId": "t1", "toolName": "bash"})
		event("agent_end", map[string]any{"willRetry": false})
		event("agent_settled", map[string]any{"aborted": false})
	case scriptMalformed:
		for _, raw := range []string{
			"this is not json",
			`{"type":`,
			`[1,2,3]`,
			`{}`,
			`{"type":"response","id":"c999","success":true}`,
		} {
			fmt.Println(raw)
		}
		event("agent_start", nil)
		event("agent_end", map[string]any{"willRetry": false})
		event("agent_settled", map[string]any{"aborted": false})
	case scriptChatter:
		for {
			event("agent_start", nil)
			time.Sleep(2 * time.Millisecond)
		}
	case scriptFlood:
		for {
			event("message_update", nil)
		}
	case scriptGarbage:
		for {
			fmt.Println("warning: something is wrong")
			time.Sleep(20 * time.Millisecond)
		}
	case scriptBacklogExit:
		for range 1100 {
			event("message_update", nil)
		}
		event("agent_settled", map[string]any{"aborted": false})
		os.Exit(0)
	case scriptSilentAck:
		// Acked the prompt above, then goes silent forever.
		blockForever()
	case scriptSettleExit:
		// Settle and die immediately: the settle record must still be
		// observed within the driver's flush window after process exit.
		event("agent_settled", map[string]any{"aborted": false})
		os.Exit(0)
	case scriptGrandkid:
		event("agent_start", nil)
		event("agent_settled", map[string]any{"aborted": false})
		// Give the driver a beat to fetch per-turn stats before exiting.
		time.Sleep(200 * time.Millisecond)
		startFakeGrandchild()
		os.Exit(0)
	}
}

// startFakeGrandchild re-execs this binary as a silent descendant that
// inherits stdout, keeping the pipe open past the parent's exit.
func startFakeGrandchild() {
	//nolint:gosec // G204: the binary is this very test binary, re-exec'd.
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), fakeEnv+"="+scriptGrandSleep)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "fake pi: grandchild: %v\n", err)
		os.Exit(2)
	}
}

// steps builds a script that plays one group of steps per prompt, counted
// across every process sharing the log. Each step is one of:
//
//	{json}        write the record to stdout
//	sleep <dur>   pause
//	log <text>    append a marker to the fake's log
//	await <text>  wait until the log contains text
//	eof           close stdout and keep running
//	exit          exit with status 0
func steps(groups ...[]string) string {
	joined := make([]string, len(groups))
	for i, g := range groups {
		joined[i] = strings.Join(g, "\n")
	}
	return stepsPrefix + strings.Join(joined, "\n---\n")
}

// runSteps plays the group belonging to the latest prompt.
func runSteps(script string) {
	readFakeLog := func() string {
		b, err := os.ReadFile(os.Getenv(fakeLogEnv)) //nolint:gosec // G703: test-owned log path.
		if err != nil {
			fmt.Fprintf(os.Stderr, "fake pi: read log: %v\n", err)
			os.Exit(2)
		}
		return string(b)
	}
	groups := strings.Split(script, "\n---\n")
	prompts := strings.Count(readFakeLog(), `"type":"prompt"`)
	for _, step := range strings.Split(groups[min(prompts, len(groups))-1], "\n") {
		verb, arg, _ := strings.Cut(step, " ")
		switch {
		case strings.HasPrefix(step, "{"):
			fmt.Printf("%s\n", step)
		case verb == "sleep":
			d, err := time.ParseDuration(arg)
			if err != nil {
				fmt.Fprintf(os.Stderr, "fake pi: bad step %q\n", step)
				os.Exit(2)
			}
			time.Sleep(d)
		case verb == "log":
			fakeLog("%s", arg)
		case verb == "await":
			for !strings.Contains(readFakeLog(), arg) {
				time.Sleep(5 * time.Millisecond)
			}
		case verb == "eof":
			_ = os.Stdout.Close()
		case verb == "exit":
			os.Exit(0)
		default:
			fmt.Fprintf(os.Stderr, "fake pi: bad step %q\n", step)
			os.Exit(2)
		}
	}
}
