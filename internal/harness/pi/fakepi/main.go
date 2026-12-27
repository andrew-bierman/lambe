// Command fakepi is a scriptable stand-in for `pi --mode rpc`, used by the
// end-to-end tests that run the real lambe binary with the pi harness. It
// speaks Pi's JSONL protocol on stdio and models the parts of the pi-swarm
// extension a supervisor can observe: the "Start swarm" dialog, the coloured
// "swarm" footer status, coordinator turns that settle while members are still
// working, and members that are real child processes in Pi's process group.
//
// Behavior comes from the environment:
//
//	LAMBE_FAKE_DIR           directory for the records below (required)
//	LAMBE_FAKE_PI            scenario for every prompt:
//	    solo                 a tool call that waits for the release file, writes
//	                         done.txt, and settles
//	    dialog               a swarm_plan tool call that blocks on a select
//	                         dialog with no timeout; once cancelled, the agent
//	                         does the work alone and settles
//	    swarm                starts members and settles while they work; the
//	                         members finish after the release file appears
//	LAMBE_FAKE_SWARM_END     how a finished swarm reports: "done" (default),
//	                         inside a coordinator turn, or "clear", between turns
//	LAMBE_FAKE_SILENT_FIRST  "1" makes the first swarm, across all processes,
//	                         send nothing more once it has settled
//	LAMBE_FAKE_SURVIVE       "1" keeps Pi running after stdin EOF and SIGTERM
//
// Records in LAMBE_FAKE_DIR:
//
//	spawns.log    one "pid unix-nano" line per prompt
//	events.jsonl  one Event per observable step
//	release       created by the test: held work may finish
//
// Every process exits once LAMBE_FAKE_DIR is gone, so an aborted test leaves
// nothing behind.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

const (
	// poll is how often waits re-check the file system.
	poll = 50 * time.Millisecond
	// statusEvery spaces the status refreshes of a healthy swarm.
	statusEvery = 200 * time.Millisecond
	// memberCount is the number of child processes in one swarm.
	memberCount = 3
	// stopGrace is how long an orderly shutdown waits before it kills members.
	stopGrace = 5 * time.Second
)

// Event is one line of events.jsonl.
type Event struct {
	// At is the event time in Unix nanoseconds.
	At int64 `json:"at"`
	// PID is the recording process.
	PID int `json:"pid"`
	// Name is the step: prompt, dialog-answer, settled-live, member-start,
	// member-term, member-done, or work-done.
	Name string `json:"name"`
	// Text carries the prompt or the raw dialog answer.
	Text string `json:"text,omitempty"`
}

// command is the union of the stdin records the fake understands.
type command struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Message   string `json:"message"`
	Cancelled bool   `json:"cancelled"`
}

// record is one stdout record; its fields depend on the type.
type record map[string]any

type fake struct {
	dir     string
	session string

	outMu sync.Mutex

	mu        sync.Mutex
	streaming bool
	members   []*exec.Cmd

	answers chan command
}

func main() {
	dir := os.Getenv("LAMBE_FAKE_DIR")
	if dir == "" {
		fmt.Fprintln(os.Stderr, "fakepi: LAMBE_FAKE_DIR is required")
		os.Exit(2)
	}
	if len(os.Args) == 3 && os.Args[1] == "member" {
		runMember(dir, os.Args[2] == "0")
		return
	}
	f := &fake{dir: dir, session: "fake", answers: make(chan command, 1)}
	for i, arg := range os.Args {
		if arg == "--session-id" && i+1 < len(os.Args) {
			f.session = os.Args[i+1]
		}
	}
	survive := os.Getenv("LAMBE_FAKE_SURVIVE") == "1"
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, syscall.SIGHUP)
	if survive {
		// Writing to a dead supervisor's pipe must not end the process.
		signal.Ignore(syscall.SIGPIPE)
	}
	eof := make(chan struct{})
	go func() { f.serve(); close(eof) }()
	if survive {
		for exists(dir) {
			time.Sleep(poll)
		}
		return
	}
	select {
	case <-eof:
	case <-term:
	}
	f.stopMembers()
}

// serve reads commands until stdin closes.
func (f *fake) serve() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 16<<20)
	for in.Scan() {
		var cmd command
		if err := json.Unmarshal(in.Bytes(), &cmd); err != nil {
			f.send(record{"type": "response", "command": "parse", "success": false, "error": err.Error()})
			continue
		}
		switch cmd.Type {
		case "extension_ui_response":
			f.note("dialog-answer", in.Text())
			select {
			case f.answers <- cmd:
			default:
			}
		case "prompt":
			f.setStreaming(true)
			f.logSpawn()
			f.note("prompt", cmd.Message)
			f.respond(cmd, record{"disposition": "started"})
			go f.turn()
		case "get_state":
			f.mu.Lock()
			streaming := f.streaming
			f.mu.Unlock()
			f.respond(cmd, record{"isStreaming": streaming, "sessionId": f.session})
		case "get_session_stats":
			f.respond(cmd, record{"sessionId": f.session, "tokens": record{"total": 1}, "cost": 0})
		default:
			// Steers and aborts are acknowledged without starting a turn, as an
			// idle coordinator does.
			f.respond(cmd, nil)
		}
	}
}

// turn runs the configured scenario for one prompt.
func (f *fake) turn() {
	switch os.Getenv("LAMBE_FAKE_PI") {
	case "dialog":
		f.dialogTurn()
	case "swarm":
		f.swarmTurn()
	default:
		f.agentTurn("bash", func() {
			f.awaitRelease()
			f.finishWork()
		})
	}
}

// agentTurn emits one full agent run around a single tool call.
func (f *fake) agentTurn(tool string, work func()) {
	f.setStreaming(true)
	f.send(record{"type": "agent_start"})
	id := tool + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	f.send(record{"type": "tool_execution_start", "toolCallId": id, "toolName": tool})
	work()
	f.send(record{"type": "tool_execution_end", "toolCallId": id, "toolName": tool, "isError": false})
	f.send(record{"type": "message_end", "message": record{
		"role": "assistant", "stopReason": "stop",
		"content": []record{{"type": "text", "text": "turn finished"}},
	}})
	f.send(record{"type": "agent_end", "willRetry": false})
	f.setStreaming(false)
	f.send(record{"type": "agent_settled"})
}

func (f *fake) dialogTurn() {
	f.agentTurn("swarm_plan", func() {
		f.send(record{
			"type": "extension_ui_request", "id": "dialog-1", "method": "select",
			"title": "Start swarm plan?", "options": []string{"Start", "Edit a brief", "Cancel"},
		})
		// The real dialog has no timeout, so neither has this one.
		if answer := <-f.answers; answer.ID != "dialog-1" || !answer.Cancelled {
			select {} // still waiting for a usable answer
		}
		f.finishWork()
	})
}

func (f *fake) swarmTurn() {
	silent := false
	f.agentTurn("swarm_plan", func() {
		f.startMembers()
		f.status(liveStatus(memberCount))
		if os.Getenv("LAMBE_FAKE_SILENT_FIRST") == "1" {
			// O_EXCL makes exactly one swarm, across processes, the silent one.
			m, err := os.OpenFile(filepath.Join(f.dir, "silent"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-owned directory
			if silent = err == nil; silent {
				_ = m.Close()
			}
		}
	})
	f.note("settled-live", "")
	if silent {
		return
	}
	finished := make(chan struct{})
	go func() {
		f.waitMembers()
		close(finished)
	}()
	// A member's post wakes the coordinator for a turn that settles while the
	// swarm is still live.
	time.Sleep(statusEvery)
	f.agentTurn("read_board", func() {})
	f.note("settled-live", "")
	tick := time.NewTicker(statusEvery)
	defer tick.Stop()
	for live := true; live; {
		select {
		case <-finished:
			live = false
		case <-tick.C:
			f.status(liveStatus(memberCount))
		}
	}
	f.finishWork()
	if os.Getenv("LAMBE_FAKE_SWARM_END") == "clear" {
		f.send(record{"type": "extension_ui_request", "id": "status", "method": "setStatus", "statusKey": "swarm"})
		return
	}
	f.agentTurn("swarm_finish", func() { f.status(style(2, "done")) })
}

// status sends the swarm footer status, coloured as Pi's theme does.
func (f *fake) status(state string) {
	f.send(record{
		"type": "extension_ui_request", "id": "status", "method": "setStatus",
		"statusKey": "swarm", "statusText": style(5, "⬡ ") + "plan " + state,
	})
}

func liveStatus(members int) string {
	return style(2, fmt.Sprintf("%d working", members-1)) + style(8, " · 1 waiting")
}

func style(color int, text string) string {
	return fmt.Sprintf("\x1b[38;5;%dm%s\x1b[39m", color, text)
}

// startMembers spawns the members in this process's group, as pi-swarm does.
func (f *fake) startMembers() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members = nil
	for i := range memberCount {
		cmd := exec.Command(os.Args[0], "member", strconv.Itoa(i)) // #nosec G204 G702 -- re-executes this test binary
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "fakepi: start member:", err)
			os.Exit(1)
		}
		f.members = append(f.members, cmd)
	}
}

func (f *fake) waitMembers() {
	f.mu.Lock()
	members := f.members
	f.mu.Unlock()
	for _, m := range members {
		_ = m.Wait()
	}
}

// stopMembers is the orderly session shutdown: SIGTERM, a grace period, then
// SIGKILL for members that ignored it.
func (f *fake) stopMembers() {
	f.mu.Lock()
	members := f.members
	f.mu.Unlock()
	signalAll := func(sig syscall.Signal) (alive bool) {
		for _, m := range members {
			var err error
			switch sig {
			case syscall.SIGKILL:
				err = m.Process.Kill()
			case 0:
				err = proc.KillProcess(m.Process.Pid, 0)
			default:
				err = m.Process.Signal(sig)
			}
			if err == nil && proc.ProcessAlive(m.Process.Pid) {
				alive = true
			}
		}
		return alive
	}
	signalAll(syscall.SIGTERM)
	for deadline := time.Now().Add(stopGrace); time.Now().Before(deadline); time.Sleep(poll) {
		if !signalAll(0) {
			return
		}
	}
	signalAll(syscall.SIGKILL)
}

// runMember is one swarm member: it works until released. A stubborn member
// ignores SIGTERM.
func runMember(dir string, stubborn bool) {
	f := &fake{dir: dir}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	f.note("member-start", "")
	for !exists(filepath.Join(dir, "release")) {
		select {
		case <-term:
			f.note("member-term", "")
			if !stubborn {
				os.Exit(1)
			}
		case <-time.After(poll):
		}
		if !exists(dir) {
			os.Exit(1)
		}
	}
	f.note("member-done", "")
}

func (f *fake) awaitRelease() {
	for !exists(filepath.Join(f.dir, "release")) {
		if !exists(f.dir) {
			os.Exit(1)
		}
		time.Sleep(poll)
	}
}

// finishWork writes the artifact the completion gate asks for.
func (f *fake) finishWork() {
	if err := os.WriteFile("done.txt", []byte("done\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fakepi: write done.txt:", err)
		return
	}
	f.note("work-done", "")
}

func (f *fake) setStreaming(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streaming = v
}

func (f *fake) respond(cmd command, data record) {
	out := record{"type": "response", "command": cmd.Type, "success": true}
	if cmd.ID != "" {
		out["id"] = cmd.ID
	}
	if data != nil {
		out["data"] = data
	}
	f.send(out)
}

func (f *fake) send(r record) {
	line, err := json.Marshal(r)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakepi: encode:", err)
		return
	}
	f.outMu.Lock()
	defer f.outMu.Unlock()
	_, _ = os.Stdout.Write(append(line, '\n'))
}

func (f *fake) logSpawn() {
	f.appendLine("spawns.log", fmt.Sprintf("%d %d", os.Getpid(), time.Now().UnixNano()))
}

func (f *fake) note(name, text string) {
	line, err := json.Marshal(Event{At: time.Now().UnixNano(), PID: os.Getpid(), Name: name, Text: text})
	if err == nil {
		f.appendLine("events.jsonl", string(line))
	}
}

// appendLine appends one record; O_APPEND keeps concurrent processes' lines
// whole.
func (f *fake) appendLine(name, line string) {
	file, err := os.OpenFile(filepath.Join(f.dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- test-owned directory
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	_, _ = fmt.Fprintln(file, line)
}

func exists(path string) bool {
	_, err := os.Stat(path) // #nosec G703 -- test-owned directory
	return !errors.Is(err, os.ErrNotExist)
}
