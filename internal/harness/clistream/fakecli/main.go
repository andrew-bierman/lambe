// SPDX-License-Identifier: GPL-3.0-or-later

// Command fakecli imitates the stream-json mode of Claude Code and agy for
// tests. Its first argument picks the protocol ("claude" or "agy"); the driver
// appends the real CLI's flags after it. The first word of each user message
// picks the behavior of that turn:
//
//	replay FILE   print the captured frames in FILE as the turn
//	env NAME      answer with NAME's value and the working directory
//	args          answer with the command line
//	sleep         run a tool until steered or interrupted
//	quiet DUR     run a tool that prints nothing for DUR
//	stall         go silent with no tool running
//	stubborn      as stall, and ignore SIGTERM
//	exit          write to stderr and exit 3
//	garbage       print a line that is not JSON, then answer
//	ask           ask the host for permission and answer with its decision
//	denied        answer after a tool was denied
//	usage-limit   report a retry that waits for a usage window
//
// Any other message is answered "echo: MESSAGE". With LAMBE_FAKE_E2E=1 every
// message instead follows the supervision script: append "pid unix-nano
// session" to LAMBE_FAKE_DIR/spawns.log, stay quiet inside a tool for
// LAMBE_FAKE_QUIET, and write done.txt, except on the very first message.
// Protocols named in LAMBE_FAKE_LIMITED report an exhausted quota instead, and
// every message appends "protocol model $LAMBE_FAKE_EXTRA" to runs.log.
//
// With LAMBE_FAKE_SAVE=DUR it takes DUR after stdin closes to write "saved" to
// LAMBE_FAKE_DIR, like a CLI that finishes its transcript before exiting.
//
// Conversations are files in LAMBE_FAKE_DIR, so resuming one that was never
// saved fails the way the real CLIs fail.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// object is a JSON object under construction.
type object map[string]any

type message struct {
	id, text string
}

type cli struct {
	proto     string
	model     string
	session   string
	dir       string
	input     chan message
	interrupt chan string // carries claude's request ID
	answer    chan string // the host's permission decision
	pending   []message   // queued while a turn runs
	step      int
	turns     int
}

func main() {
	c := &cli{dir: os.Getenv("LAMBE_FAKE_DIR"), input: make(chan message, 16), interrupt: make(chan string, 1), answer: make(chan string, 1)}
	if len(os.Args) < 2 {
		fail("usage: fakecli claude|agy [flags]")
	}
	c.proto = os.Args[1]
	fs := flag.NewFlagSet(c.proto, flag.ExitOnError)
	in, out := fs.String("input-format", "", ""), fs.String("output-format", "", "")
	resume, conversation, newID := fs.String("resume", "", ""), fs.String("conversation", "", ""), fs.String("session-id", "", "")
	model := fs.String("model", "", "")
	for _, name := range []string{"p", "verbose", "include-partial-messages", "replay-user-messages"} {
		fs.Bool(name, false, "")
	}
	_ = fs.Parse(os.Args[2:])
	c.model = *model
	if *in != "stream-json" || *out != "stream-json" {
		fail("not in stream-json mode")
	}
	if os.Getenv("LAMBE_FAKE_START") == "hang" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	saved := *resume + *conversation
	c.session = saved
	if saved != "" {
		if _, err := os.Stat(c.file(saved)); err != nil {
			c.missing()
		}
	} else if c.session = *newID; c.proto == "agy" {
		c.session = fmt.Sprintf("agy-%d", os.Getpid())
	}
	if c.proto == "agy" {
		c.save()
		emit(object{"event": "init", "conversation_id": c.session, "init": object{"model": "fake"}})
		sigint := make(chan os.Signal, 1)
		signal.Notify(sigint, syscall.SIGINT)
		go func() { <-sigint; c.interrupt <- "" }()
	}
	go c.read()
	for msg := range c.input {
		c.turn(msg)
		for len(c.pending) > 0 {
			next := c.pending[0]
			c.pending = c.pending[1:]
			c.turn(next)
		}
	}
	if grace, err := time.ParseDuration(os.Getenv("LAMBE_FAKE_SAVE")); err == nil {
		time.Sleep(grace)
		if err := os.WriteFile(filepath.Join(c.dir, "saved"), nil, 0o600); err != nil {
			fail(err.Error())
		}
	}
	if os.Getenv("LAMBE_FAKE_SURVIVE") == "1" {
		signal.Ignore(syscall.SIGPIPE)
		time.Sleep(time.Minute)
	}
}

func (c *cli) file(id string) string { return filepath.Join(c.dir, "session-"+id) }

func (c *cli) save() {
	if err := os.WriteFile(c.file(c.session), nil, 0o600); err != nil {
		fail(err.Error())
	}
}

func (c *cli) missing() {
	if c.proto == "claude" {
		detail := "No conversation found with session ID: " + c.session
		emit(object{"type": "result", "subtype": "error_during_execution", "is_error": true, "session_id": c.session, "errors": []string{detail}, "startup_failure_reason": "resume_target_not_found"})
		fail(detail)
	}
	detail := fmt.Sprintf("conversation %q not found", c.session)
	emit(object{"event": "result", "result": object{"conversation_id": c.session, "status": "ERROR", "error": detail}})
	fail("error: " + detail)
}

// read decodes stdin until it closes.
func (c *cli) read() {
	defer close(c.input)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var in struct {
			Type      string `json:"type"`
			Event     string `json:"event"`
			UUID      string `json:"uuid"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
			Response struct {
				Response struct {
					Behavior string `json:"behavior"`
				} `json:"response"`
			} `json:"response"`
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &in); err != nil {
			fail(err.Error())
		}
		switch {
		case in.Type == "user" || in.Event == "user":
			if in.Message.Role != "user" || len(in.Message.Content) != 1 {
				fail("malformed user message: " + scanner.Text())
			}
			c.input <- message{id: in.UUID, text: in.Message.Content[0].Text}
		case in.Type == "control_response":
			c.answer <- in.Response.Response.Behavior
		case in.Request.Subtype == "initialize":
			emit(object{"type": "control_response", "response": object{"subtype": "success", "request_id": in.RequestID}})
		case in.Request.Subtype == "interrupt":
			c.interrupt <- in.RequestID
		default:
			fail("unexpected input: " + scanner.Text())
		}
	}
}

func (c *cli) turn(msg message) {
	if c.proto == "claude" {
		c.save()
		emit(object{"type": "system", "subtype": "init", "session_id": c.session, "model": "fake"})
		c.replayed(msg)
	} else {
		c.stepUpdate("user_input", "DONE", nil)
	}
	c.turns++
	if os.Getenv("LAMBE_FAKE_E2E") == "1" {
		c.supervised(msg)
		return
	}
	verb, arg, _ := strings.Cut(msg.text, " ")
	switch verb {
	case "replay":
		frames, err := os.ReadFile(arg) // #nosec G304 -- test fixture named by the test
		if err != nil {
			fail(err.Error())
		}
		_, _ = os.Stdout.Write(frames)
	case "env":
		dir, _ := os.Getwd()
		c.reply(msg, os.Getenv(arg)+" "+dir)
	case "args":
		c.reply(msg, strings.Join(os.Args[2:], " "))
	case "sleep":
		c.sleep(msg)
	case "quiet":
		d, err := time.ParseDuration(arg)
		if err != nil {
			fail(err.Error())
		}
		c.tool(true)
		time.Sleep(d)
		c.tool(false)
		c.reply(msg, "waited")
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
	case "stall":
		time.Sleep(time.Minute)
	case "exit":
		_, _ = fmt.Fprintln(os.Stderr, "fake crash")
		os.Exit(3)
	case "garbage":
		_, _ = fmt.Println("warning: something else printed this")
		c.reply(msg, "still here")
	case "ask":
		emit(object{"type": "control_request", "request_id": "ask-1", "request": object{"subtype": "can_use_tool", "tool_name": "Bash"}})
		c.reply(msg, <-c.answer)
	case "denied":
		c.result(msg, object{"permission_denials": []object{{"tool_name": "Bash"}}})
	case "usage-limit":
		emit(object{"type": "system", "subtype": "api_retry", "attempt": 1, "max_retries": 10, "retry_delay_ms": 3600000, "error_status": 429, "error": "rate_limit", "usage_limit": object{"resets_at": time.Now().Add(time.Hour).Unix()}})
		time.Sleep(time.Minute)
	default:
		c.reply(msg, "echo: "+msg.text)
	}
}

// supervised is the end-to-end script described in the package comment.
func (c *cli) supervised(msg message) {
	path := filepath.Join(c.dir, "spawns.log")
	log, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- test directory
	if err != nil {
		fail(err.Error())
	}
	info, err := log.Stat()
	if err != nil {
		fail(err.Error())
	}
	first := info.Size() == 0
	c.record()
	_, _ = fmt.Fprintf(log, "%d %d %s\n", os.Getpid(), time.Now().UnixNano(), c.session)
	_ = log.Close()
	if strings.Contains(os.Getenv("LAMBE_FAKE_LIMITED"), c.proto) {
		c.limited(msg)
		return
	}
	if !first {
		quiet, _ := time.ParseDuration(os.Getenv("LAMBE_FAKE_QUIET"))
		c.tool(true)
		time.Sleep(quiet)
		if err := os.WriteFile("done.txt", []byte("done\n"), 0o600); err != nil {
			fail(err.Error())
		}
		c.tool(false)
	}
	c.reply(msg, "finished")
}

// record notes how the turn was launched: "protocol model extra-env".
func (c *cli) record() {
	runs, err := os.OpenFile(filepath.Join(c.dir, "runs.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- test directory
	if err != nil {
		fail(err.Error())
	}
	_, _ = fmt.Fprintf(runs, "%s %s %s\n", c.proto, cmp.Or(c.model, "-"), cmp.Or(os.Getenv("LAMBE_FAKE_EXTRA"), "-"))
	_ = runs.Close()
}

// limited ends the turn the way each CLI reports an exhausted quota.
func (c *cli) limited(msg message) {
	if c.proto == "agy" {
		c.finish("ERROR", "RESOURCE_EXHAUSTED: individual quota reached, resets in 2h")
		return
	}
	c.result(msg, object{"subtype": "error_during_execution", "is_error": true, "api_error_status": 429, "result": "You've hit your session limit"})
}

// sleep holds a tool open until the host intervenes.
func (c *cli) sleep(msg message) {
	c.tool(true)
	select {
	case steer := <-c.input:
		c.tool(false)
		if c.proto == "agy" { // answered as a turn of its own
			c.pending = append(c.pending, steer)
			c.reply(msg, "slept")
			return
		}
		c.replayed(steer)
		c.reply(msg, "steered: "+steer.text)
	case id := <-c.interrupt:
		if c.proto == "agy" {
			c.finish("ERROR", "interrupted")
			fail("error: interrupted")
		}
		emit(object{"type": "control_response", "response": object{"subtype": "success", "request_id": id, "response": object{"still_queued": []string{}}}})
		c.tool(false)
		c.result(msg, object{"subtype": "error_during_execution", "is_error": true, "terminal_reason": "aborted_tools", "errors": []string{"interrupted"}})
	}
}

func (c *cli) replayed(msg message) {
	emit(object{"type": "user", "uuid": msg.id, "isReplay": true, "message": object{"role": "user", "content": []object{{"type": "text", "text": msg.text}}}})
}

func (c *cli) tool(start bool) {
	if c.proto == "agy" {
		if start {
			c.stepUpdate("tool", "ACTIVE", object{"tool_name": "run_command"})
			c.step-- // the finished step keeps its index
		} else {
			c.stepUpdate("tool", "DONE", object{"tool_name": "run_command"})
		}
		return
	}
	if start {
		emit(object{"type": "assistant", "message": object{"role": "assistant", "content": []object{{"type": "tool_use", "id": "tool-1", "name": "Bash"}}}})
		return
	}
	emit(object{"type": "user", "message": object{"role": "user", "content": []object{{"type": "tool_result", "tool_use_id": "tool-1"}}}})
}

// reply finishes the turn successfully with text.
func (c *cli) reply(msg message, text string) {
	if c.proto == "agy" {
		c.stepUpdate("agent_response", "DONE", object{"text_delta": text})
		c.finish("SUCCESS", "")
		return
	}
	emit(object{"type": "assistant", "message": object{"role": "assistant", "content": []object{{"type": "text", "text": text}}, "usage": object{"input_tokens": 40, "output_tokens": 10}}})
	c.result(msg, object{"result": text})
}

func (c *cli) result(msg message, fields object) {
	frame := object{
		"type": "result", "subtype": "success", "is_error": false, "session_id": c.session,
		"user_message_uuids": []string{msg.id}, "total_cost_usd": 0.5 * float64(c.turns),
		"modelUsage": object{"fake": object{"inputTokens": 40 * c.turns, "outputTokens": 10 * c.turns, "contextWindow": 200}},
	}
	for k, v := range fields {
		frame[k] = v
	}
	emit(frame)
}

func (c *cli) stepUpdate(kind, state string, fields object) {
	step := object{"conversation_id": c.session, "step_index": c.step, "state": state, "step_type": kind}
	for k, v := range fields {
		step[k] = v
	}
	c.step++
	emit(object{"event": "step_update", "step_update": step})
}

func (c *cli) finish(status, detail string) {
	emit(object{"event": "result", "result": object{
		"conversation_id": c.session, "status": status, "error": detail,
		"usage": object{"input_tokens": 40 * c.turns, "output_tokens": 10 * c.turns, "total_tokens": 50 * c.turns},
	}})
}

func emit(frame object) {
	line, err := json.Marshal(frame)
	if err != nil {
		fail(err.Error())
	}
	_, _ = os.Stdout.Write(slices.Concat(line, []byte("\n")))
}

func fail(detail string) {
	_, _ = fmt.Fprintln(os.Stderr, detail)
	os.Exit(1)
}
