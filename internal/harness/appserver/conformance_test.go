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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

const (
	conformanceScenarioEnv = "LAMBE_APPSERVER_CONFORMANCE"
	conformanceFatalEnv    = "LAMBE_APPSERVER_CONFORMANCE_FATAL"
)

// replyLog is a diagnostic sink that signals each write.
type replyLog struct {
	mu    sync.Mutex
	text  strings.Builder
	wrote chan struct{}
}

func (l *replyLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case l.wrote <- struct{}{}:
	default:
	}
	return l.text.Write(p)
}

func (l *replyLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// waitLines blocks until n complete lines arrived.
func (l *replyLog) waitLines(t *testing.T, n int) string {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for strings.Count(l.String(), "\n") < n {
		select {
		case <-l.wrote:
		case <-timeout:
			t.Fatalf("got %q, want %d lines", l.String(), n)
		}
	}
	return l.String()
}

// scenarioOptions launches this test binary as the named fixture server, using
// the bash -lc invocation Symphony requires.
func scenarioOptions(t *testing.T, name string) Options {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir() // keeps the developer's login scripts out of the fixture
	return Options{
		Argv: []string{"bash", "-lc", "exec '" + strings.ReplaceAll(bin, "'", `'\''`) + "' '-test.run=^TestConformanceServer$'"},
		Dir:  t.TempDir(),
		Env: append(os.Environ(), conformanceScenarioEnv+"="+name, "HOME="+home,
			"GORACE=atexit_sleep_ms=0"),
		ReadTimeout: 20 * time.Second, SilenceAfter: 20 * time.Second,
	}
}

func drainEvents(d *Driver) []harness.Event {
	var events []harness.Event
	for len(d.Events()) > 0 {
		events = append(events, <-d.Events())
	}
	return events
}

func assistantText(events []harness.Event) []string {
	var texts []string
	for _, event := range events {
		if message, ok := event.(harness.MessageCompletedEvent); ok {
			texts = append(texts, message.Text)
		}
	}
	return texts
}

// server is the fixture side of the stdio protocol. Its methods panic on a
// protocol violation; TestConformanceServer reports that on stderr and exits.
type server struct {
	in     *bufio.Reader
	client []string // raw client lines, in order
	turns  int
}

func (s *server) read() frame {
	line, err := s.in.ReadString('\n')
	if err != nil {
		panic(fmt.Sprintf("read client message: %v", err))
	}
	s.client = append(s.client, strings.TrimSuffix(line, "\n"))
	var msg frame
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		panic(fmt.Sprintf("client frame %q: %v", line, err))
	}
	return msg
}

func (s *server) expect(method string) frame {
	msg := s.read()
	if msg.Method != method {
		panic(fmt.Sprintf("client sent %+v, want %s", msg, method))
	}
	return msg
}

func (s *server) raw(text string) {
	if _, err := os.Stdout.WriteString(text); err != nil {
		panic(err)
	}
}

func (s *server) line(format string, args ...any) { s.raw(fmt.Sprintf(format, args...) + "\n") }

func (s *server) handshake() {
	s.line(`{"id":%s,"result":{"userAgent":"fake"}}`, s.expect("initialize").ID)
	s.expect("initialized")
	s.line(`{"id":%s,"result":{"thread":{"id":"thread"}}}`, s.expect("thread/start").ID)
}

func (s *server) startTurn() {
	id := s.expect("turn/start").ID
	s.turns++
	s.line(`{"id":%s,"result":{"turn":{"id":"turn-%d","status":"inProgress"}}}`, id, s.turns)
}

func (s *server) message(text string) string {
	return fmt.Sprintf(`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn-%d","item":{"type":"agentMessage","text":%q}}}`, s.turns, text)
}

func (s *server) completed(status string) string {
	return fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn-%d","status":%q}}}`, s.turns, status)
}

// request sends a server request and returns the client's reply to it.
func (s *server) request(id, method string) frame {
	s.line(`{"id":%s,"method":%q,"params":{"threadId":"thread","turnId":"turn-%d"}}`, id, method, s.turns)
	reply := s.read()
	if string(reply.ID) != id || reply.Method != "" {
		panic(fmt.Sprintf("reply to %s = %+v, want id %s", method, reply, id))
	}
	return reply
}

func (s *server) drain() {
	for {
		if _, err := s.in.ReadString('\n'); err != nil {
			return
		}
	}
}

const (
	largeMessage    = 9 << 20
	oversizedFrame  = 11 << 20
	usageUpdateBody = `{"threadId":"thread","turnId":"turn-1","tokenUsage":{"modelContextWindow":1000,` +
		`"total":{"inputTokens":700,"outputTokens":80,"totalTokens":780,"cachedInputTokens":600,"cacheWriteInputTokens":11},` +
		`"last":{"inputTokens":240,"outputTokens":10,"totalTokens":250}}}`
)

// scenarios holds the fixture servers, keyed by the name scenarioOptions uses.
// Requests under "request/" are generated in TestConformanceServer.
var scenarios = map[string]func(*server){
	"launch": func(s *server) {
		cwd, err := os.Getwd()
		if err != nil {
			panic(err)
		}
		// Protocol-shaped diagnostics must never reach the frame reader.
		fmt.Fprintln(os.Stderr, "warning: not JSON {")
		s.handshake()
		s.startTurn()
		fmt.Fprintln(os.Stderr, s.completed("failed"))
		record, err := json.Marshal(append([]string{cwd}, s.client...))
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(os.Stderr, "record "+string(record))
		s.line("%s", s.completed("completed"))
		s.drain()
	},
	"interleaved": func(s *server) {
		id := s.expect("initialize").ID
		s.line(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"limitId":"early"}}}`)
		if reply := s.request(`"early"`, "item/fileChange/requestApproval"); string(reply.Result) != `{"decision":"decline"}` {
			panic("early approval was not declined")
		}
		s.line(`{"id":999,"result":{}}`) // answers nothing the client sent
		s.line(`{"id":%s,"result":{}}`, id)
		s.expect("initialized")
		s.line(`{"id":%s,"result":{"thread":{"id":"thread"}}}`, s.expect("thread/start").ID)
		// The whole turn arrives before the response that names it.
		id = s.expect("turn/start").ID
		s.turns++
		s.line("%s", s.message("before response"))
		s.line("%s", s.completed("completed"))
		s.line(`{"id":%s,"result":{"turn":{"id":"turn-1","status":"inProgress"}}}`, id)
		// Late traffic for a finished turn must not settle the next one.
		id = s.expect("turn/start").ID
		s.line("%s", s.message("late"))
		s.line("%s", s.completed("failed"))
		s.turns++
		s.line(`{"id":%s,"result":{"turn":{"id":"turn-2","status":"inProgress"}}}`, id)
		s.line("%s", s.message("second"))
		s.line("%s", s.completed("completed"))
		s.drain()
	},
	"late-response": func(s *server) {
		s.handshake()
		s.startTurn()
		abandoned := s.expect("turn/steer")
		s.line(`{"method":"test/received","params":{"threadId":"thread","turnId":"turn-1"}}`)
		current := s.expect("turn/steer") // sent once the client gave up on the first
		s.line(`{"id":%s,"error":{"code":-32000,"message":"stale answer"}}`, abandoned.ID)
		s.line(`{"id":%s,"result":{"turnId":"turn-1"}}`, current.ID)
		s.line("%s", s.completed("completed"))
		s.drain()
	},
	"out-of-order": func(s *server) {
		s.handshake()
		s.startTurn()
		first, second := s.expect("turn/steer"), s.expect("turn/steer")
		for _, steer := range []frame{second, first} {
			if strings.Contains(string(steer.Params), "reject me") {
				s.line(`{"id":%s,"error":{"code":-32000,"message":"rejected"}}`, steer.ID)
			} else {
				s.line(`{"id":%s,"result":{"turnId":"turn-1"}}`, steer.ID)
			}
		}
		s.line("%s", s.completed("completed"))
		s.drain()
	},
	"framing": func(s *server) {
		s.handshake()
		s.startTurn()
		// One write carries a request and half of the next frame. The reply
		// proves the client consumed the first part before the rest exists.
		split := s.message("split é frame")
		cut := strings.Index(split, "é") + 1 // inside a UTF-8 sequence
		s.raw(`{"id":1,"method":"item/tool/call","params":{}}` + "\n" + split[:cut])
		s.read()
		// The rest arrives together with two more frames.
		s.raw(split[cut:] + "\n" + s.message("coalesced") + "\n" + s.message(strings.Repeat("x", largeMessage)) + "\n")
		s.raw(s.completed("completed")) // unterminated final frame, then EOF
	},
	"oversized": func(s *server) {
		s.handshake()
		s.startTurn()
		s.line("%s", s.message(strings.Repeat("x", oversizedFrame)))
		s.drain()
	},
	"truncated": func(s *server) {
		s.handshake()
		s.startTurn()
		done := s.completed("completed")
		s.raw(done[:len(done)-2])
	},
	"ambiguous-response": func(s *server) {
		s.handshake()
		s.line(`{"id":%s}`, s.expect("turn/start").ID)
		s.drain()
	},
	"exit": func(s *server) {
		s.handshake()
		s.startTurn()
		os.Exit(7)
	},
	"interrupted": func(s *server) {
		s.handshake()
		s.startTurn()
		s.line("%s", s.completed("interrupted"))
		s.drain()
	},
	"unknown-status": func(s *server) {
		s.handshake()
		s.startTurn()
		s.line("%s", s.completed("paused"))
		s.drain()
	},
	// One tool call that stays quiet well past a short silence window.
	"quiet-tool": func(s *server) {
		s.handshake()
		s.startTurn()
		item := func(method string) {
			s.line(`{"method":%q,"params":{"threadId":"thread","turnId":"turn-1","item":{"type":"commandExecution","id":"call-1"}}}`, method)
		}
		item("item/started")
		time.Sleep(1500 * time.Millisecond)
		item("item/completed")
		s.line("%s", s.completed("completed"))
		s.drain()
	},
	// The tool finishes and the server then hangs.
	"stall-after-tool": func(s *server) {
		s.handshake()
		s.startTurn()
		for _, method := range []string{"item/started", "item/completed"} {
			s.line(`{"method":%q,"params":{"threadId":"thread","turnId":"turn-1","item":{"type":"commandExecution","id":"call-1"}}}`, method)
		}
		s.drain()
	},
	// The server exits between turns while a process outside its group still
	// holds the stderr it inherited.
	"exit-leaving-child": func(s *server) {
		s.line(`{"id":%s,"result":{"userAgent":"fake"}}`, s.expect("initialize").ID)
		s.expect("initialized")
		s.line(`{"id":%s,"result":{"thread":{"id":"thread"}}}`, s.read().ID) // thread/start or thread/resume
		s.startTurn()
		child := exec.Command("sleep", "8")
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			panic(err)
		}
		s.line("%s", s.completed("completed"))
	},
	"telemetry": func(s *server) {
		s.handshake()
		s.startTurn()
		s.line(`{"method":"thread/tokenUsage/updated","params":%s}`, usageUpdateBody)
		s.line(`{"method":"thread/tokenUsage/updated","params":%s}`, strings.Replace(usageUpdateBody, `"turn-1"`, `"other"`, 1))
		s.line(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"limitId":"codex_model","limitName":"Model","rateLimitReachedType":"rate_limit_reached",` +
			`"primary":{"usedPercent":42,"windowDurationMins":300,"resetsAt":1768266123},"secondary":null}}}`)
		s.line("%s", s.completed("completed"))
		s.drain()
	},
}

func TestConformanceServer(t *testing.T) {
	name := os.Getenv(conformanceScenarioEnv)
	if name == "" {
		t.Skip("subprocess fixture")
	}
	defer func() {
		if failure := recover(); failure != nil {
			fmt.Fprintln(os.Stderr, "fixture server:", failure)
			os.Exit(1)
		}
		os.Exit(0)
	}()
	s := &server{in: bufio.NewReaderSize(os.Stdin, 1<<20)}
	if method, ok := strings.CutPrefix(name, "request/"); ok {
		s.handshake()
		s.startTurn()
		ids := []string{`"opaque-id"`, `9007199254740993`}
		if os.Getenv(conformanceFatalEnv) != "" {
			ids = ids[:1] // the client ends the turn after answering once
		}
		for _, id := range ids {
			reply, err := json.Marshal(s.request(id, method))
			if err != nil {
				panic(err)
			}
			fmt.Fprintln(os.Stderr, "reply "+string(reply))
		}
		s.line("%s", s.completed("completed"))
		s.drain()
		return
	}
	scenarios[name](s)
}

// §17.5: launch uses the workspace cwd and bash -lc, startup follows the
// protocol, and diagnostic stderr stays separate from the protocol stream.
func TestSymphony175LaunchAndStartup(t *testing.T) {
	t.Parallel()
	opts := scenarioOptions(t, "launch")
	workspace, err := filepath.EvalSymlinks(opts.Dir)
	if err != nil {
		t.Fatal(err)
	}
	opts.Dir = workspace
	var stderr bytes.Buffer
	opts.Stderr = &stderr
	d := fakeDriver(t, opts)
	out, err := d.Run(t.Context(), "rendered prompt")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("turn = %+v, %v; stderr noise must not end it\n%s", out, err, stderr.String())
	}
	if err := d.Close(t.Context()); err != nil { // joins the stderr copier
		t.Fatal(err)
	}
	if !strings.HasPrefix(stderr.String(), "warning: not JSON {\n") {
		t.Errorf("diagnostics were not forwarded: %q", stderr.String())
	}
	_, record, _ := strings.Cut(stderr.String(), "record ")
	var got []string
	if err := json.Unmarshal([]byte(record), &got); err != nil {
		t.Fatalf("fixture record %q: %v", record, err)
	}
	quoted, err := json.Marshal(workspace)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		workspace,
		`{"id":1,"method":"initialize","params":{"clientInfo":{"name":"lambe","title":"Lambe","version":"1"}}}`,
		`{"method":"initialized","params":{}}`,
		`{"id":2,"method":"thread/start","params":{"cwd":` + string(quoted) + `,"approvalPolicy":"never","sandbox":"workspace-write"}}`,
		`{"id":3,"method":"turn/start","params":{"threadId":"thread","cwd":` + string(quoted) +
			`,"input":[{"type":"text","text":"rendered prompt","text_elements":[]}],"approvalPolicy":"never","sandboxPolicy":{"type":"workspaceWrite","writableRoots":[` +
			string(quoted) + `],"excludeSlashTmp":true,"excludeTmpdirEnvVar":true}}}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("cwd and client messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An empty child environment must stay empty: the caller strips tracker
// secrets from it, so falling back to the host environment would leak them.
func TestSymphony175EmptyEnvironmentIsNotInherited(t *testing.T) {
	t.Setenv("LAMBE_TEST_TRACKER_TOKEN", "canary")
	var stderr bytes.Buffer
	d := fakeDriver(t, Options{
		Argv: []string{"/bin/sh", "-c", `read -r init; echo "token=[$LAMBE_TEST_TRACKER_TOKEN]" >&2`},
		Dir:  t.TempDir(), Env: []string{}, Stderr: &stderr, ReadTimeout: 10 * time.Second,
	})
	if err := d.Start(t.Context()); err == nil {
		t.Fatal("startup succeeded without a server")
	}
	if got := stderr.String(); got != "token=[]\n" {
		t.Errorf("child saw %q", got)
	}
}

// §17.5: the request/response read timeout is enforced during startup and the
// unresponsive process does not survive it.
func TestSymphony175StartupReadTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ method, script string }{
		{"initialize", `cat >/dev/null`},
		{"thread/start", `read -r init; echo '{"id":1,"result":{}}'; cat >/dev/null`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			pgid := 0
			d := fakeDriver(t, Options{
				Argv: []string{"/bin/sh", "-c", tc.script}, Dir: t.TempDir(), ReadTimeout: 2 * time.Second,
				Persist: func(p int, _ string) error { pgid = p; return nil },
			})
			started := time.Now()
			err := d.Start(t.Context())
			if elapsed := time.Since(started); elapsed > 5*d.opts.ReadTimeout {
				t.Errorf("startup took %s with a %s read timeout", elapsed, d.opts.ReadTimeout)
			}
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "read "+tc.method) {
				t.Errorf("startup = %v, want a %s read timeout", err, tc.method)
			}
			if pgid <= 0 || proc.GroupAlive(pgid) {
				t.Errorf("process group %d survived the failed startup", pgid)
			}
		})
	}
}

// §17.5: protocol updates may precede the response they belong to, and
// traffic for a finished turn must not affect the next one.
func TestSymphony175InterleavedMessages(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, scenarioOptions(t, "interleaved"))
	for _, want := range []string{"before response", "second"} {
		out, err := d.Run(t.Context(), "go")
		if err != nil || out.Kind != harness.OutcomeSettled {
			t.Fatalf("turn %q = %+v, %v", want, out, err)
		}
		if got := assistantText(drainEvents(d)); len(got) != 1 || got[0] != want {
			t.Errorf("messages = %q, want only %q", got, want)
		}
	}
}

// §17.5: a reply that arrives after its request was abandoned is discarded rather
// than answering a later request.
func TestSymphony175LateResponse(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, scenarioOptions(t, "late-response"))
	if err := d.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer cancel()
		for event := range d.Events() {
			if unknown, ok := event.(harness.UnknownEvent); ok && unknown.Type == "test/received" {
				return
			}
		}
	}()
	if err := d.Steer(ctx, "abandoned"); !errors.Is(err, context.Canceled) {
		t.Fatalf("unanswered steer = %v, want context.Canceled", err)
	}
	if err := d.Steer(t.Context(), "current"); err != nil {
		t.Errorf("steer after a late response = %v", err)
	}
}

// §17.5: concurrent requests are matched to responses by ID, not by order.
func TestSymphony175OutOfOrderResponses(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, scenarioOptions(t, "out-of-order"))
	if err := d.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	go func() { accepted <- d.Steer(t.Context(), "accept me") }()
	if err := d.Steer(t.Context(), "reject me"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("rejected steer = %v", err)
	}
	if err := <-accepted; err != nil {
		t.Errorf("accepted steer = %v", err)
	}
}

// §17.5: newline framing survives split, coalesced, large and unterminated
// final frames.
func TestSymphony175TransportFraming(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, scenarioOptions(t, "framing"))
	out, err := d.Run(t.Context(), "go")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("turn = %+v, %v", out, err)
	}
	got := assistantText(drainEvents(d))
	if len(got) != 3 || got[0] != "split é frame" || got[1] != "coalesced" || len(got[2]) != largeMessage {
		t.Errorf("received %d messages, want split, coalesced and large frames intact", len(got))
	}
}

// §17.5 and §10.3: broken frames, subprocess exit and turn cancellation fail
// the turn promptly instead of leaving it to a watchdog.
func TestSymphony175BrokenTurnsFail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scenario string
		kind     harness.OutcomeKind
		message  string
	}{
		{"oversized", harness.OutcomeProcessExited, "token too long"},
		{"truncated", harness.OutcomeProcessExited, "invalid Codex app-server frame"},
		{"ambiguous-response", harness.OutcomeProcessExited, "invalid Codex app-server response envelope"},
		{"exit", harness.OutcomeProcessExited, "app-server disconnected"},
		{"interrupted", harness.OutcomeFailed, "app-server turn interrupted"},
		{"unknown-status", harness.OutcomeFailed, `terminal turn status "paused"`},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Parallel()
			d := fakeDriver(t, scenarioOptions(t, tc.scenario))
			out, err := d.Run(t.Context(), "go")
			if err == nil || out.Kind != tc.kind || out.Err == nil || !strings.Contains(out.Err.Error(), tc.message) {
				t.Errorf("turn = %+v, %v; want %s with %q", out, err, tc.kind, tc.message)
			}
		})
	}
}

// §17.5: approvals are declined, unsupported tools are rejected without ending
// the session, and input requests are answered and fail the turn.
func TestSymphony175ServerRequests(t *testing.T) {
	t.Parallel()
	const (
		declined    = `"result":{"decision":"decline"}`
		toolFailure = `"result":{"success":false,"contentItems":[{"type":"inputText","text":"Unsupported Lambe client tool"}]}`
		noInput     = `"error":{"code":-32601,"message":"Lambe cannot provide interactive input"}`
		unsupported = `"error":{"code":-32601,"message":"Unsupported Lambe client request"}`
	)
	for _, tc := range []struct {
		method, reply string
		fails         bool
	}{
		{"item/commandExecution/requestApproval", declined, false},
		{"item/fileChange/requestApproval", declined, false},
		{"item/tool/call", toolFailure, false},
		{"future/request", unsupported, false},
		{"item/tool/requestUserInput", noInput, true},
		{"item/permissions/requestApproval", noInput, true},
		{"mcpServer/elicitation/request", noInput, true},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			opts := scenarioOptions(t, "request/"+tc.method)
			replies := 2
			if tc.fails {
				replies = 1
				opts.Env = append(opts.Env, conformanceFatalEnv+"=1")
			}
			stderr := &replyLog{wrote: make(chan struct{}, 1)}
			opts.Stderr = stderr
			d := fakeDriver(t, opts)
			out, err := d.Run(t.Context(), "go")
			if tc.fails {
				if err == nil || out.Kind != harness.OutcomeFailed || !strings.Contains(out.Err.Error(), tc.method) {
					t.Errorf("turn = %+v, %v; want a failure naming the request", out, err)
				}
			} else if err != nil || out.Kind != harness.OutcomeSettled {
				t.Errorf("turn = %+v, %v; want the session to continue", out, err)
			}
			want := `reply {"id":"opaque-id",` + tc.reply + "}\n" + `reply {"id":9007199254740993,` + tc.reply + "}\n"
			if tc.fails {
				want, _, _ = strings.Cut(want, `reply {"id":9`)
			}
			if got := stderr.waitLines(t, replies); got != want {
				t.Errorf("client replies:\n%swant:\n%s", got, want)
			}
		})
	}
}

// §17.5: usage and rate-limit telemetry is extracted from protocol events.
func TestSymphony175Telemetry(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, scenarioOptions(t, "telemetry"))
	out, err := d.Run(t.Context(), "go")
	if err != nil || out.Kind != harness.OutcomeSettled || out.Stats == nil {
		t.Fatalf("turn = %+v, %v", out, err)
	}
	var usages []harness.SessionStats
	var limits []harness.RateLimitSnapshot
	for _, event := range drainEvents(d) {
		switch event := event.(type) {
		case harness.TokenUsageEvent:
			usages = append(usages, event.Stats)
		case harness.RateLimitsEvent:
			limits = append(limits, event.Snapshot)
		}
	}
	if len(usages) != 1 {
		t.Fatalf("usage events = %+v, want only the active turn's", usages)
	}
	for name, s := range map[string]harness.SessionStats{"event": usages[0], "outcome": *out.Stats} {
		if s.InputTokens != 700 || s.OutputTokens != 80 || s.TotalTokens != 780 || s.CacheReadTokens != 600 || s.CacheWriteTokens != 11 {
			t.Errorf("%s token totals = %+v", name, s)
		}
		if s.ContextTokens == nil || *s.ContextTokens != 250 || s.ContextWindow != 1000 || s.ContextPercent == nil || *s.ContextPercent != 25 {
			t.Errorf("%s context usage = %+v", name, s)
		}
	}
	if len(limits) != 1 {
		t.Fatalf("rate-limit events = %+v", limits)
	}
	got := limits[0]
	if got.ID != "codex_model" || got.Name != "Model" || got.ReachedType != "rate_limit_reached" || got.Secondary != nil || got.Primary == nil {
		t.Fatalf("rate-limit snapshot = %+v", got)
	}
	want := harness.RateLimitWindow{UsedPercent: 42, Duration: 5 * time.Hour, ResetsAt: time.Unix(1768266123, 0).UTC()}
	if *got.Primary != want {
		t.Errorf("primary window = %+v, want %+v", *got.Primary, want)
	}
}
