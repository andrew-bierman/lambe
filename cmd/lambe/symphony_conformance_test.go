// SPDX-License-Identifier: GPL-3.0-or-later

package main

// Spec §17.6 and §17.7 through the real CLI: each case runs `lambe run
// --symphony` as a child process and asserts on its exit code, its stderr and,
// where enabled, its state API.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// symphonyHost is one isolated CLI environment: its own home, state directory,
// workspace root and fixture board. The board starts with its issue finished,
// so a host stays idle until openBoard.
type symphonyHost struct {
	t        *testing.T
	root     string
	workflow string
	logs     *processLogBuffer
}

func newSymphonyHost(t *testing.T) *symphonyHost {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	h := &symphonyHost{t: t, root: root, workflow: filepath.Join(root, "project", "WORKFLOW.md"), logs: &processLogBuffer{}}
	must(t, os.Mkdir(filepath.Dir(h.workflow), 0o700))
	// Suppress host login scripts while preserving production's bash -lc argv.
	must(t, os.WriteFile(filepath.Join(root, "bash"), []byte("#!/bin/sh\nexec /bin/bash --noprofile \"$@\"\n"), 0o700)) // #nosec G306 -- test executable
	must(t, os.WriteFile(filepath.Join(root, "terminal"), nil, 0o600))
	must(t, os.WriteFile(h.workflow, []byte(h.workflowText()), 0o600))
	return h
}

func (h *symphonyHost) workflowText() string {
	h.t.Helper()
	bin, err := os.Executable()
	must(h.t, err)
	argv, err := json.Marshal([]string{bin, "-test.run=^TestSymphonyHostChild$", "--", "tracker"})
	must(h.t, err)
	return fmt.Sprintf(`---
tracker:
  kind: command
  active_states: [Todo]
  terminal_states: [Done]
  provider:
    command: %s
    secret_env: [LAMBE_SYMPHONY_FIXTURE_TOKEN]
workspace:
  root: %q
polling:
  interval_ms: 50
codex:
  command: %q
---
Work on {{ issue.identifier }}.
`, argv, filepath.Join(h.root, "workspaces"), "exec "+shellQuoteFixture(bin)+" -test.run=^TestSymphonyHostChild$ -- agent")
}

// openBoard makes the fixture issue active, so the host dispatches it.
func (h *symphonyHost) openBoard() { must(h.t, os.Remove(filepath.Join(h.root, "terminal"))) }

// command builds `lambe run --symphony args...` in dir.
func (h *symphonyHost) command(dir string, args ...string) *exec.Cmd {
	h.t.Helper()
	bin, err := os.Executable()
	must(h.t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	h.t.Cleanup(cancel)
	argv := append([]string{"-test.run=^TestSymphonyHostChild$", "--", "lambe", "run", "--symphony"}, args...)
	cmd := exec.CommandContext(ctx, bin, argv...) // #nosec G204 -- current test executable
	cmd.Dir, cmd.WaitDelay = dir, time.Second
	cmd.Env = []string{
		"PATH=" + h.root + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + h.root, "XDG_CONFIG_HOME=" + filepath.Join(h.root, "config"),
		"LAMBE_STATE_DIR=" + filepath.Join(h.root, "state"), "LAMBE_SYMPHONY_HOST_ROOT=" + h.root,
		"LAMBE_SYMPHONY_FIXTURE_TOKEN=local-test-token", "GORACE=atexit_sleep_ms=0",
	}
	cmd.Stdout, cmd.Stderr = h.logs, h.logs
	return cmd
}

// symphonyProcess is a started host whose exit is observed exactly once.
type symphonyProcess struct {
	*symphonyHost
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (h *symphonyHost) start(cmd *exec.Cmd) *symphonyProcess {
	h.t.Helper()
	must(h.t, cmd.Start())
	p := &symphonyProcess{symphonyHost: h, cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	h.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.done
	})
	return p
}

// await polls ready until it holds, failing if the host exits first. The
// host's own 30 second bound ends the wait.
func (p *symphonyProcess) await(phase string, ready func() bool) {
	p.t.Helper()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !ready() {
		select {
		case <-p.done:
			p.t.Fatalf("host exited while waiting for %s: %v\n%s", phase, p.err, p.logs)
		case <-poll.C:
		}
	}
}

func (p *symphonyProcess) awaitLog(msg string) {
	p.t.Helper()
	p.await(fmt.Sprintf("log %q", msg), func() bool { return len(p.records(msg)) > 0 })
}

// records returns the structured log records carrying msg.
func (h *symphonyHost) records(msg string) []map[string]any {
	var found []map[string]any
	for line := range strings.Lines(h.logs.String()) {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			found = append(found, rec)
		}
	}
	return found
}

// stop sends sig and requires a clean exit 0.
func (p *symphonyProcess) stop(sig os.Signal) {
	p.t.Helper()
	must(p.t, p.cmd.Process.Signal(sig))
	<-p.done
	if p.err != nil {
		p.t.Fatalf("exit after %v = %v, want success\n%s", sig, p.err, p.logs)
	}
}

// TestSymphonyHostChild is the subprocess body for the hosts above.
func TestSymphonyHostChild(t *testing.T) {
	root := os.Getenv("LAMBE_SYMPHONY_HOST_ROOT")
	if root == "" {
		t.Skip("subprocess fixture")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	switch args[0] {
	case "lambe":
		os.Exit(execute(args[1:], os.Stdin, os.Stdout, os.Stderr))
	case "tracker":
		must(t, symphonyTrackerFixture(root))
	case "agent":
		must(t, symphonyHostAgent(root))
	default:
		t.Fatalf("unknown fixture mode %q", args[0])
	}
	os.Exit(0)
}

// symphonyHostAgent speaks enough of the app-server protocol to hold one turn
// open after reporting usage the way Codex does: absolute thread totals that
// repeat and grow, each with a delta that must not be counted.
func symphonyHostAgent(root string) error {
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(scan.Bytes(), &request); err != nil {
			return err
		}
		result := map[string]string{
			"initialize":   `{}`,
			"thread/start": `{"thread":{"id":"thread-1"}}`,
			"turn/start":   `{"turn":{"id":"turn-1","status":"inProgress"}}`,
		}[request.Method]
		if result == "" {
			continue
		}
		fmt.Printf("{\"id\":%s,\"result\":%s}\n", request.ID, result)
		if request.Method != "turn/start" {
			continue
		}
		fmt.Fprintln(os.Stderr, "agent diagnostic")
		for _, usage := range [][3]int{{100, 20, 120}, {100, 20, 120}, {250, 50, 300}} {
			fmt.Printf(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"inputTokens":%d,"outputTokens":%d,"totalTokens":%d},"last":{"inputTokens":7000,"outputTokens":7000,"totalTokens":14000}}}}`+"\n", usage[0], usage[1], usage[2])
		}
		for _, used := range []int{40, 55} {
			fmt.Printf(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":%d,"windowDurationMins":300,"resetsAt":1900000000}}}}`+"\n", used)
		}
		if err := os.WriteFile(filepath.Join(root, "turn-open"), nil, 0o600); err != nil { // #nosec G703 -- test-controlled reexec environment
			return err
		}
	}
	return scan.Err()
}

// TestSymphonyConformance17_7Lifecycle covers workflow selection and the clean
// exit. A malformed override file sits in both places the standard profile
// reads, so these runs also show that --symphony ignores them.
func TestSymphonyConformance17_7Lifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		dir    string // relative to the host root
		args   []string
		signal os.Signal
	}{
		{"positional path, SIGTERM", ".", []string{"project/WORKFLOW.md"}, syscall.SIGTERM},
		{"default ./WORKFLOW.md, SIGINT", "project", nil, syscall.SIGINT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSymphonyHost(t)
			must(t, os.MkdirAll(filepath.Join(h.root, "config", "lambe"), 0o700))
			for _, path := range []string{"config/lambe/overrides.yaml", "project/.lambe.local.yaml"} {
				must(t, os.WriteFile(filepath.Join(h.root, path), []byte("not_a_setting: ["), 0o600))
			}
			p := h.start(h.command(filepath.Join(h.root, tc.dir), tc.args...))
			p.awaitLog("lambe daemon running")
			p.stop(tc.signal)
			if len(h.records("lambe daemon stopped")) != 1 {
				t.Fatalf("no orderly shutdown record:\n%s", h.logs)
			}
		})
	}
}

// TestSymphonyConformance17_7StartupFailure covers nonzero exits and, for
// §17.6, that each validation failure tells the operator what to correct.
func TestSymphonyConformance17_7StartupFailure(t *testing.T) {
	t.Parallel()
	edit := func(old, replacement string) func(*symphonyHost) {
		return func(h *symphonyHost) {
			text := strings.Replace(h.workflowText(), old, replacement, 1)
			if text == h.workflowText() {
				h.t.Fatalf("workflow has no %q", old)
			}
			must(h.t, os.WriteFile(h.workflow, []byte(text), 0o600))
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*symphonyHost)
		dir   string // relative to the host root; "" is the project
		args  []string
		exit  int
		want  string
	}{
		// ./WORKFLOW.md exists here: a bad explicit path must not fall back to it.
		{name: "nonexistent explicit path", args: []string{"missing.md"}, exit: 1, want: "missing.md: no such file"},
		{name: "missing default", dir: ".", exit: 1, want: "WORKFLOW.md: no such file"},
		{name: "directory as path", args: []string{"."}, exit: 1, want: "must be a regular file"},
		{name: "invalid front matter", setup: edit("polling:", "polling: ["), exit: 1, want: "load Symphony workflow"},
		{name: "unsupported tracker", setup: edit("kind: command", "kind: carrier-pigeon"), exit: 1, want: "tracker.kind"},
		{name: "missing credential", setup: edit("LAMBE_SYMPHONY_FIXTURE_TOKEN", "LAMBE_SYMPHONY_ABSENT_TOKEN"), exit: 1, want: "LAMBE_SYMPHONY_ABSENT_TOKEN"},
		{name: "two paths", args: []string{"WORKFLOW.md", "WORKFLOW.md"}, exit: 2, want: "expected one workflow path"},
		{name: "--harness-override", args: []string{"--harness-override", "claude"}, exit: 2, want: "cannot be combined with --symphony"},
		{name: "--model-override", args: []string{"--model-override", "opus"}, exit: 2, want: "cannot be combined with --symphony"},
		{name: "--fallback-harness-override", args: []string{"--fallback-harness-override", "pi"}, exit: 2, want: "cannot be combined with --symphony"},
		{name: "--max-turns-override", args: []string{"--max-turns-override", "3"}, exit: 2, want: "cannot be combined with --symphony"},
		{name: "--override", args: []string{"--override", "max_turns=3"}, exit: 2, want: "cannot be combined with --symphony"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSymphonyHost(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			dir := filepath.Dir(h.workflow)
			if tc.dir != "" {
				dir = filepath.Join(h.root, tc.dir)
			}
			err := h.command(dir, tc.args...).Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exit {
				t.Fatalf("exit = %v, want code %d\n%s", err, tc.exit, h.logs)
			}
			out := h.logs.String()
			if !strings.Contains(out, tc.want) {
				t.Errorf("output does not explain the failure with %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "goroutine ") || strings.Contains(out, "lambe daemon running") {
				t.Errorf("startup failure was not clean:\n%s", out)
			}
		})
	}

	t.Run("workspace held by a running host", func(t *testing.T) {
		t.Parallel()
		h := newSymphonyHost(t)
		p := h.start(h.command(h.root, h.workflow))
		p.awaitLog("lambe daemon running")
		second := h.command(h.root, h.workflow)
		out := &processLogBuffer{}
		second.Stdout, second.Stderr = out, out
		var exit *exec.ExitError
		if err := second.Run(); !errors.As(err, &exit) || exit.ExitCode() != exitLockHeld {
			t.Fatalf("second host exit = %v, want code %d\n%s", err, exitLockHeld, out)
		}
		p.stop(syscall.SIGTERM)
	})
}

// TestSymphonyConformance17_6LogSinkFailure breaks the log sink and requires
// the host to dispatch work and still exit cleanly.
func TestSymphonyConformance17_6LogSinkFailure(t *testing.T) {
	t.Parallel()
	dispatches := func(p *symphonyProcess) {
		p.openBoard()
		p.await("an agent turn after the log sink failed", func() bool {
			_, err := os.Stat(filepath.Join(p.root, "turn-open"))
			return err == nil
		})
		p.stop(syscall.SIGTERM)
	}
	t.Run("reader goes away", func(t *testing.T) {
		t.Parallel()
		h := newSymphonyHost(t)
		reader, writer, err := os.Pipe()
		must(t, err)
		defer func() { _ = reader.Close() }()
		cmd := h.command(h.root, h.workflow)
		cmd.Stderr = writer
		p := h.start(cmd)
		must(t, writer.Close())
		lines := bufio.NewScanner(reader)
		for running := false; !running; running = strings.Contains(lines.Text(), "lambe daemon running") {
			if !lines.Scan() {
				t.Fatalf("host closed its log before running: %v", lines.Err())
			}
		}
		must(t, reader.Close())
		dispatches(p)
	})
	t.Run("device full", func(t *testing.T) {
		t.Parallel()
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skip("no /dev/full on this platform")
		}
		defer func() { _ = full.Close() }()
		h := newSymphonyHost(t)
		cmd := h.command(h.root, h.workflow)
		cmd.Stderr = full
		dispatches(h.start(cmd))
	})
}

// TestSymphonyConformance13_7StateAPI runs one turn and reads it back over the
// shipped HTTP extension.
func TestSymphonyConformance13_7StateAPI(t *testing.T) {
	t.Parallel()
	h := newSymphonyHost(t)
	failingHook := strings.Replace(h.workflowText(), "polling:", "hooks:\n  after_run: exit 3\npolling:", 1)
	must(t, os.WriteFile(h.workflow, []byte(failingHook), 0o600))
	h.openBoard()
	cfg := filepath.Join(h.root, "lambe.yaml")
	must(t, os.WriteFile(cfg, []byte("stateapi:\n  enable: true\n"), 0o600))
	p := h.start(h.command(h.root, "--config", cfg, h.workflow))
	p.awaitLog("agent turn started")

	var desc stateAPIDescriptor
	p.await("the state API descriptor", func() bool {
		files := stateAPIDescriptorFiles(t, filepath.Join(h.root, "state", "live"))
		if len(files) != 1 {
			return false
		}
		data, err := os.ReadFile(files[0]) // #nosec G304 -- test-owned temporary path
		return err == nil && json.Unmarshal(data, &desc) == nil
	})
	get := func(path string, into any) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+desc.Addr+path, nil)
		must(t, err)
		req.Header.Set("Authorization", "Bearer "+desc.BearerToken)
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		must(t, err)
		must(t, json.Unmarshal(body, into))
		return resp.StatusCode
	}

	var snap httpstate.SnapshotResponse
	p.await("the last usage and rate-limit updates", func() bool {
		snap = httpstate.SnapshotResponse{}
		get("/api/v1/state", &snap)
		return snap.RateLimits != nil && snap.RateLimits.Primary != nil && snap.RateLimits.Primary.UsedPercent == 55
	})
	if got := snap.CodexTotals; got == nil || got.InputTokens != 250 || got.OutputTokens != 50 || got.TotalTokens != 300 || got.SecondsRunning <= 0 {
		t.Errorf("codex_totals = %+v, want the thread's last absolute totals 250/50/300 and a live runtime", got)
	}
	if len(snap.Runs) != 1 || snap.Runs[0].Issue != "item-1" || snap.Runs[0].Identifier != "BOARD-1" || snap.Runs[0].State != "running" {
		t.Errorf("runs = %+v, want item-1 (BOARD-1) running", snap.Runs)
	}
	for _, id := range []string{"BOARD-1", "item-1"} {
		var issue httpstate.IssueResponse
		if status := get("/api/v1/"+id, &issue); status != http.StatusOK || issue.Issue != "item-1" || issue.Identifier != "BOARD-1" || issue.State != "running" {
			t.Errorf("GET /api/v1/%s = %d %+v, want the running issue", id, status, issue)
		}
	}
	var missing httpstate.ErrorResponse
	if status := get("/api/v1/BOARD-2", &missing); status != http.StatusNotFound || missing.Error != "not_found" {
		t.Errorf("unknown identifier = %d %+v, want a 404 envelope", status, missing)
	}

	p.stop(syscall.SIGINT)

	// §17.6 and §13.1: identity fields on everything logged about the issue.
	for msg, session := range map[string]bool{
		"issue claimed": false, "agent stderr": false, "after_run hook failed, ignored": false,
		"agent turn started": true, "agent turn ended": true,
	} {
		records := h.records(msg)
		if len(records) == 0 {
			t.Errorf("no %q record:\n%s", msg, h.logs)
		}
		for _, rec := range records {
			if rec["issue_id"] != "item-1" || rec["issue_identifier"] != "BOARD-1" {
				t.Errorf("%q lacks the issue identity: %v", msg, rec)
			}
			if session && rec["session_id"] != "thread-1-turn-1" {
				t.Errorf("%q lacks the session identity: %v", msg, rec)
			}
		}
	}
	if files := stateAPIDescriptorFiles(t, filepath.Join(h.root, "state", "live")); len(files) != 0 {
		t.Errorf("descriptors survive shutdown: %v", files)
	}
}
