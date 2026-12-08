// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSymphonyCLIWithLocalProtocolFixtures(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	bin, err := os.Executable()
	must(t, err)

	// Suppress host login scripts while preserving production's bash -lc argv.
	must(t, os.WriteFile(filepath.Join(root, "bash"), []byte("#!/bin/sh\nexec /bin/bash --noprofile \"$@\"\n"), 0o700)) // #nosec G306 -- test executable
	cfg := filepath.Join(root, "lambe.yaml")
	must(t, os.WriteFile(cfg, []byte("{}\n"), 0o600))
	workspace := filepath.Join(root, "workspaces")
	workflow := filepath.Join(root, "board.md")
	argv, err := json.Marshal([]string{bin, "-test.run=^TestSymphonyNativeFixtureChild$", "--", "tracker"})
	must(t, err)
	command := fmt.Sprintf("exec %s -test.run=^TestSymphonyNativeFixtureChild$ -- agent", shellQuoteFixture(bin))
	must(t, os.WriteFile(workflow, []byte(fmt.Sprintf(`---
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
  interval_ms: 100
codex:
  command: %q
  approval_policy: on-request
  thread_sandbox: read-only
  turn_sandbox_policy: {type: readOnly}
hooks:
  after_run: %q
---
{%% if attempt == nil %%}start{%% endif %%} {{ issue.identifier }}: {{ issue.labels | join: "," }}
`, argv, workspace, command, "printf after > "+shellQuoteFixture(filepath.Join(root, "after")))), 0o600))
	logPath := filepath.Join(root, "daemon.log")
	logFile, err := os.Create(logPath) // #nosec G304 -- test-owned log
	must(t, err)
	defer func() { _ = logFile.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSymphonyNativeFixtureChild$", "--", "daemon", cfg, workflow) // #nosec G204 -- current test executable
	cmd.Env = []string{
		"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
		"LAMBE_STATE_DIR=" + filepath.Join(root, "state"), "LAMBE_SYMPHONY_FIXTURE_ROOT=" + root,
		"LAMBE_SYMPHONY_FIXTURE_TOKEN=local-test-token", "GORACE=atexit_sleep_ms=0",
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	must(t, cmd.Start())
	done := make(chan struct{})
	var daemonErr error
	go func() {
		daemonErr = cmd.Wait()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	logText := func() string {
		data, _ := os.ReadFile(logPath) // #nosec G304 -- test-owned log
		return string(data)
	}
	wait := func(phase string, ready func() bool) {
		t.Helper()
		timer := time.NewTicker(20 * time.Millisecond)
		defer timer.Stop()
		for {
			if ready() {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v\n%s", phase, ctx.Err(), logText())
			case <-done:
				t.Fatalf("daemon exited while waiting for %s: %v\n%s", phase, daemonErr, logText())
			case <-timer.C:
			}
		}
	}
	observed := filepath.Join(root, "agent-workspace")
	const sessionLog = `"session_id":"fixture-thread-fixture-turn"`
	wait("the configured app-server turn", func() bool {
		_, err := os.Stat(observed)
		return err == nil && strings.Contains(logText(), sessionLog)
	})
	path, err := os.ReadFile(observed) // #nosec G304 -- test-owned observation
	must(t, err)
	rel, err := filepath.Rel(workspace, string(path))
	must(t, err)
	if rel == "." || !filepath.IsLocal(rel) {
		t.Fatalf("agent cwd = %q, outside its workspace root", path)
	}
	must(t, os.WriteFile(filepath.Join(root, "terminal"), nil, 0o600))
	wait("terminal cleanup and canceled-run hook", func() bool {
		_, wsErr := os.Stat(string(path)) // #nosec G703 -- checked against the private fixture workspace root
		_, hookErr := os.Stat(filepath.Join(root, "after"))
		return os.IsNotExist(wsErr) && hookErr == nil
	})
	must(t, cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-done:
		if daemonErr != nil {
			t.Fatalf("daemon exit: %v\n%s", daemonErr, logText())
		}
	case <-ctx.Done():
		t.Fatalf("graceful shutdown: %v\n%s", ctx.Err(), logText())
	}
	logs := logText()
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, sessionLog) && strings.Contains(line, `"issue_identifier":"BOARD-1"`) &&
			strings.Contains(line, `"issue_id":"item-1"`) {
			return
		}
	}
	t.Fatalf("missing structured session identity:\n%s", logs)
}

func shellQuoteFixture(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func TestSymphonyNativeFixtureChild(t *testing.T) {
	root := os.Getenv("LAMBE_SYMPHONY_FIXTURE_ROOT")
	if root == "" {
		t.Skip("subprocess fixture")
	}
	args := slices.Index(os.Args, "--")
	if args < 0 || args+1 >= len(os.Args) {
		t.Fatal("missing fixture mode")
	}
	switch os.Args[args+1] {
	case "daemon":
		os.Exit(execute(append([]string{"run", "--symphony", "--config"}, os.Args[args+2:]...), os.Stdin, os.Stdout, os.Stderr))
	case "tracker":
		must(t, symphonyTrackerFixture(root))
	case "agent":
		must(t, symphonyAgentFixture(root))
	default:
		t.Fatal("unknown fixture mode")
	}
	os.Exit(0)
}

func symphonyTrackerFixture(root string) error {
	if os.Getenv("LAMBE_SYMPHONY_FIXTURE_TOKEN") != "local-test-token" {
		return errors.New("tracker did not receive its declared test credential")
	}
	var req struct {
		Method string `json:"method"`
		Params struct {
			StateNames []string `json:"state_names"`
			IssueIDs   []string `json:"issue_ids"`
		} `json:"params"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		return err
	}
	state := "Todo"
	if _, err := os.Stat(filepath.Join(root, "terminal")); err == nil { // #nosec G703 -- test-controlled reexec environment
		state = "Done"
	}
	rows := json.RawMessage("[]")
	switch req.Method {
	case "fetch_issues_by_states":
		if !slices.Contains(req.Params.StateNames, state) {
			break
		}
		fallthrough
	case "fetch_issues_by_ids":
		if req.Method == "fetch_issues_by_ids" && !slices.Contains(req.Params.IssueIDs, "item-1") {
			break
		}
		rows = json.RawMessage(fmt.Sprintf(`[{"id":"item-1","identifier":"BOARD-1","title":"Check fixture","state":%q,"labels":["backend"],"dispatchable":true}]`, state))
	default:
		return fmt.Errorf("unexpected tracker request %s", req.Method)
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Version int             `json:"version"`
		Result  json.RawMessage `json:"result"`
	}{Version: 1, Result: rows})
}

func symphonyAgentFixture(root string) error {
	if _, present := os.LookupEnv("LAMBE_SYMPHONY_FIXTURE_TOKEN"); present {
		return errors.New("agent received tracker credential")
	}
	scan := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for scan.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cwd            string `json:"cwd"`
				Sandbox        string `json:"sandbox"`
				ApprovalPolicy string `json:"approvalPolicy"`
				SandboxPolicy  struct {
					Type string `json:"type"`
				} `json:"sandboxPolicy"`
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &request); err != nil {
			return err
		}
		reply := struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
		}{ID: request.ID}
		switch request.Method {
		case "initialize":
			reply.Result = json.RawMessage(`{}`)
		case "initialized":
			continue
		case "thread/start":
			if request.Params.ApprovalPolicy != "on-request" || request.Params.Sandbox != "read-only" {
				return errors.New("incorrect thread policy")
			}
			reply.Result = json.RawMessage(`{"thread":{"id":"fixture-thread"}}`)
		case "turn/start":
			params := request.Params
			if params.ApprovalPolicy != "on-request" || params.SandboxPolicy.Type != "readOnly" ||
				len(params.Input) != 1 || strings.TrimSpace(params.Input[0].Text) != "start BOARD-1: backend" {
				return errors.New("incorrect turn policy or prompt")
			}
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			if cwd != params.Cwd {
				return fmt.Errorf("turn cwd %s differs from process cwd %s", params.Cwd, cwd)
			}
			reply.Result = json.RawMessage(`{"turn":{"id":"fixture-turn","status":"inProgress"}}`)
			if err := out.Encode(reply); err != nil {
				return err
			}
			observation := filepath.Join(root, "agent-workspace")
			if err := os.WriteFile(observation+".tmp", []byte(cwd), 0o600); err != nil { // #nosec G703 -- test-controlled reexec environment
				return err
			}
			if err := os.Rename(observation+".tmp", observation); err != nil { // #nosec G703 -- test-controlled reexec environment
				return err
			}
			_, err = io.Copy(io.Discard, os.Stdin)
			return err
		default:
			return fmt.Errorf("unexpected agent request %s", request.Method)
		}
		if err := out.Encode(reply); err != nil {
			return err
		}
	}
	return scan.Err()
}
