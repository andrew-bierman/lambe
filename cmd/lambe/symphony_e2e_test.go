package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests run the real binary with --symphony. The board is a directory
// with one JSON file per issue, read through the command tracker, and the
// agent speaks the Codex app-server protocol. Both are this test binary,
// started again as TestSymphonyE2EFixtureChild.

const boardRootEnv = "LAMBE_SYMPHONY_E2E_ROOT"

// boardIssue is one issue of the fixture board, in the tracker's wire format.
type boardIssue struct {
	ID           string `json:"id"`
	Identifier   string `json:"identifier"`
	Title        string `json:"title"`
	State        string `json:"state"`
	Dispatchable bool   `json:"dispatchable"`
}

// boardTurn is what the fixture agent records when it is prompted.
type boardTurn struct {
	PID    int    `json:"pid"`
	Issue  string `json:"issue"`
	Thread string `json:"thread"`
	Dir    string `json:"dir"`
	Prompt string `json:"prompt"`
}

// boardRig is one Symphony deployment on a fixture board.
type boardRig struct {
	*supervisionRig
	workflow string
}

func newBoardRig(t *testing.T) *boardRig {
	t.Helper()
	buildBinaries(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	for _, dir := range []string{"home", "state", "bin", "board", "plan"} {
		must(t, os.Mkdir(filepath.Join(root, dir), 0o700))
	}
	// Codex starts through bash -lc; skip the host's login scripts.
	must(t, os.WriteFile(filepath.Join(root, "bin", "bash"), []byte("#!/bin/sh\nexec /bin/bash --noprofile \"$@\"\n"), 0o700)) // #nosec G306 -- test executable
	r := &boardRig{
		supervisionRig: &supervisionRig{t: t, root: root, cfg: filepath.Join(root, "lambe.yaml")},
		workflow:       filepath.Join(root, "board.md"),
	}
	r.write(r.cfg, "{}\n")
	r.env = append(os.Environ(),
		"PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+filepath.Join(root, "home"), "XDG_CONFIG_HOME="+filepath.Join(root, "home"),
		"LAMBE_STATE_DIR="+filepath.Join(root, "state"), boardRootEnv+"="+root,
		"GORACE=atexit_sleep_ms=0",
	)
	r.writeWorkflow("first")
	return r
}

// writeWorkflow replaces the workflow file in one step. The prompt starts
// with name, and so does every line the hooks log.
func (r *boardRig) writeWorkflow(name string) {
	r.t.Helper()
	bin, err := os.Executable()
	must(r.t, err)
	argv, err := json.Marshal([]string{bin, "-test.run=^TestSymphonyE2EFixtureChild$", "--", "tracker"})
	must(r.t, err)
	hook := func(event, extra string) string {
		return fmt.Sprintf("%q", fmt.Sprintf(`echo "$(basename "$(pwd)") %s %s%s" >> '%s'`, name, event, extra, filepath.Join(r.root, "hooks.log")))
	}
	r.replaceWorkflow(fmt.Sprintf(`---
tracker:
  kind: command
  active_states: [Todo]
  terminal_states: [Done]
  provider: {command: %s}
workspace: {root: %q}
polling: {interval_ms: 200}
agent: {max_retry_backoff_ms: 200}
codex:
  command: %q
hooks:
  after_create: %s
  before_run: %s
  after_run: %s
  before_remove: %s
---
%s {{ issue.identifier }} {%% if attempt == nil %%}fresh{%% else %%}attempt {{ attempt }}{%% endif %%}
`, argv, filepath.Join(r.root, "ws"), "exec "+shellQuoteFixture(bin)+" -test.run=^TestSymphonyE2EFixtureChild$ -- agent",
		hook("create", ""), hook("before", ""), hook("after", ""), hook("remove", ` $(cat turns)`), name))
}

func (r *boardRig) replaceWorkflow(body string) {
	r.t.Helper()
	r.write(r.workflow+".next", body)
	must(r.t, os.Rename(r.workflow+".next", r.workflow))
}

// put creates or moves an issue.
func (r *boardRig) put(identifier, state string) {
	r.t.Helper()
	must(r.t, writeBoardIssue(r.root, boardIssue{ID: "id-" + identifier, Identifier: identifier, Title: identifier, State: state, Dispatchable: true}))
}

// plan sets what the agent does in its next turns on an issue, one step each:
// "continue" ends the turn, "fail" fails it, "finish" moves the issue to Done
// and ends it. Without a step the agent keeps working until it is stopped.
func (r *boardRig) plan(identifier string, steps ...string) {
	r.t.Helper()
	r.write(filepath.Join(r.root, "plan", identifier), strings.Join(steps, "\n"))
}

func (r *boardRig) run(life string) (stop func()) {
	r.t.Helper()
	cmd := r.start(life, "--symphony", r.workflow)
	return func() {
		r.t.Helper()
		stopDaemon(r.t, cmd)
		if code := cmd.ProcessState.ExitCode(); code != 0 {
			r.t.Errorf("%s daemon exited %d after SIGTERM\n%s", life, code, r.logText())
		}
	}
}

// turns returns the agent's records for one issue, in order.
func (r *boardRig) turns(identifier string) (turns []boardTurn) {
	raw, _ := os.ReadFile(filepath.Join(r.root, "turns.jsonl"))
	for line := range strings.Lines(string(raw)) {
		var turn boardTurn
		if json.Unmarshal([]byte(line), &turn) == nil && turn.Issue == identifier {
			turns = append(turns, turn)
		}
	}
	return turns
}

func (r *boardRig) prompts(identifier string) (prompts []string) {
	for _, turn := range r.turns(identifier) {
		prompts = append(prompts, strings.TrimSpace(turn.Prompt))
	}
	return prompts
}

// hooks returns the hook lines of one issue's workspace, in order.
func (r *boardRig) hooks(identifier string) (events []string) {
	raw, _ := os.ReadFile(filepath.Join(r.root, "hooks.log"))
	for line := range strings.Lines(string(raw)) {
		if workspace, event, _ := strings.Cut(strings.TrimSpace(line), " "); strings.HasPrefix(workspace, identifier+"_") {
			events = append(events, event)
		}
	}
	return events
}

func (r *boardRig) waitTurns(identifier string, n int) []boardTurn {
	r.t.Helper()
	r.waitFor(300*time.Second, 50*time.Millisecond, fmt.Sprintf("%d turns on %s", n, identifier), func() bool {
		return len(r.turns(identifier)) >= n
	})
	return r.turns(identifier)
}

func (r *boardRig) waitRemoved(dir string) {
	r.t.Helper()
	r.waitFor(300*time.Second, 50*time.Millisecond, "removal of "+dir, func() bool { return !boardPathExists(dir) })
}

func boardPathExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func (r *boardRig) expect(what string, got []string, want ...string) {
	r.t.Helper()
	if !slices.Equal(got, want) {
		r.t.Errorf("%s = %q, want %q\n%s", what, got, want, r.logText())
	}
}

// Three issues take different routes over one board: one needs two turns, one
// fails and is retried, one is paused by a person and resumed. A fourth is
// never eligible. Workspaces outlive everything but a terminal state.
func TestE2ESymphonyBoardLifecycle(t *testing.T) {
	t.Parallel()
	rig := newBoardRig(t)
	rig.plan("LONG-1", "continue", "finish")
	rig.plan("FLAKY-1", "fail", "finish")
	for _, id := range []string{"LONG-1", "FLAKY-1", "PAUSED-1"} {
		rig.put(id, "Todo")
	}
	must(t, writeBoardIssue(rig.root, boardIssue{ID: "id-HELD-1", Identifier: "HELD-1", Title: "not eligible", State: "Todo"}))
	stop := rig.run("only")

	paused := rig.capture(rig.waitTurns("PAUSED-1", 1)[0].PID)
	rig.put("PAUSED-1", "Backlog")
	rig.waitFor(300*time.Second, 50*time.Millisecond, "the paused issue's agent to stop", func() bool {
		return !paused.running() && slices.Contains(rig.hooks("PAUSED-1"), "first after")
	})

	long, flaky := rig.waitTurns("LONG-1", 2), rig.waitTurns("FLAKY-1", 2)
	rig.waitRemoved(long[0].Dir)
	rig.waitRemoved(flaky[0].Dir)

	workspace := rig.turns("PAUSED-1")[0].Dir
	if !boardPathExists(filepath.Join(workspace, "turns")) {
		t.Fatalf("pausing the issue removed its work\n%s", rig.logText())
	}
	rig.plan("PAUSED-1", "finish")
	rig.put("PAUSED-1", "Todo")
	resumed := rig.waitTurns("PAUSED-1", 2)
	rig.waitRemoved(workspace)
	stop()

	if long[0].PID != long[1].PID || long[0].Thread != long[1].Thread {
		t.Errorf("the second turn left the live thread: %+v", long)
	}
	if flaky[0].Dir != flaky[1].Dir || resumed[0].Dir != workspace || resumed[1].Dir != workspace {
		t.Errorf("a workspace was not reused: %+v %+v", flaky, resumed)
	}
	if got := rig.prompts("LONG-1"); got[0] != "first LONG-1 fresh" || strings.Contains(got[1], got[0]) {
		t.Errorf("prompts = %q, want the workflow prompt once and then guidance", got)
	}
	rig.expect("prompts of the failed issue", rig.prompts("FLAKY-1"), "first FLAKY-1 fresh", "first FLAKY-1 attempt 1")
	rig.expect("prompts of the paused issue", rig.prompts("PAUSED-1"), "first PAUSED-1 fresh", "first PAUSED-1 fresh")
	rig.expect("prompts of the ineligible issue", rig.prompts("HELD-1"))
	rig.expect("hooks of the long issue", rig.hooks("LONG-1"),
		"first create", "first before", "first after", "first remove xx")
	twoRuns := []string{"first create", "first before", "first after", "first before", "first after", "first remove xx"}
	rig.expect("hooks of the failed issue", rig.hooks("FLAKY-1"), twoRuns...)
	rig.expect("hooks of the paused issue", rig.hooks("PAUSED-1"), twoRuns...)
}

// The workflow is edited under a running agent, first badly and then well, and
// the daemon is then killed. The next life rebuilds its work from the board
// and the workspaces alone.
func TestE2ESymphonyWorkflowReloadAndRestart(t *testing.T) {
	t.Parallel()
	rig := newBoardRig(t)
	rig.put("OLD-1", "Todo")
	first := rig.start("first", "--symphony", rig.workflow)
	old := rig.waitTurns("OLD-1", 1)[0]
	oldAgent := rig.capture(old.PID)

	// Nothing new starts while the workflow is invalid.
	rejected := func() int { return strings.Count(rig.logText(), "workflow dispatch preflight") }
	rig.replaceWorkflow("---\nagent: invalid\n---\nbroken {{ issue.identifier }}\n")
	rig.waitFor(300*time.Second, 50*time.Millisecond, "the invalid workflow to block dispatch", func() bool { return rejected() > 0 })
	rig.put("NEW-1", "Todo")
	seen := rejected()
	rig.waitFor(300*time.Second, 50*time.Millisecond, "more blocked scans", func() bool { return rejected() >= seen+2 })
	rig.expect("prompts under an invalid workflow", rig.prompts("NEW-1"))
	if !oldAgent.running() {
		t.Fatalf("an invalid workflow stopped the running agent\n%s", rig.logText())
	}

	rig.writeWorkflow("second")
	fresh := rig.waitTurns("NEW-1", 1)[0]
	if !oldAgent.running() || len(rig.turns("OLD-1")) != 1 {
		t.Fatalf("a workflow edit disturbed the running agent\n%s", rig.logText())
	}
	newAgent := rig.capture(fresh.PID)
	must(t, first.Process.Kill())
	_ = first.Wait()
	rig.waitFor(30*time.Second, 50*time.Millisecond, "the agents to follow their daemon", func() bool {
		return !oldAgent.running() && !newAgent.running()
	})

	// One issue is finished by hand while no daemon runs.
	rig.put("OLD-1", "Done")
	rig.plan("NEW-1", "finish")
	stop := rig.run("second")
	again := rig.waitTurns("NEW-1", 2)
	rig.waitRemoved(fresh.Dir)
	rig.waitRemoved(old.Dir)
	stop()

	if again[1].Dir != fresh.Dir {
		t.Errorf("restart moved the workspace from %s to %s", fresh.Dir, again[1].Dir)
	}
	rig.expect("prompts of the finished issue", rig.prompts("OLD-1"), "first OLD-1 fresh")
	rig.expect("prompts of the interrupted issue", rig.prompts("NEW-1"), "second NEW-1 fresh", "second NEW-1 fresh")
	// A killed daemon runs no after_run hook.
	rig.expect("hooks of the finished issue", rig.hooks("OLD-1"), "first create", "first before", "second remove x")
	rig.expect("hooks of the interrupted issue", rig.hooks("NEW-1"),
		"second create", "second before", "second before", "second after", "second remove xx")
}

// TestSymphonyE2EFixtureChild is the board's tracker command and its agent.
func TestSymphonyE2EFixtureChild(t *testing.T) {
	root := os.Getenv(boardRootEnv)
	if root == "" {
		t.Skip("subprocess fixture")
	}
	var err error
	switch mode := os.Args[len(os.Args)-1]; mode {
	case "tracker":
		err = serveBoard(root)
	case "agent":
		err = serveBoardAgent(root)
	default:
		err = fmt.Errorf("unknown fixture mode %q", mode)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func boardPath(root, identifier string) string {
	return filepath.Join(root, "board", identifier+".json")
}

func writeBoardIssue(root string, issue boardIssue) error {
	body, err := json.Marshal(issue)
	if err != nil {
		return err
	}
	path := boardPath(root, issue.Identifier)
	if err := os.WriteFile(path+".next", body, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".next", path)
}

func readBoardIssue(path string) (issue boardIssue, err error) {
	body, err := os.ReadFile(path) // #nosec G304 -- test-owned board
	if err != nil {
		return issue, err
	}
	return issue, json.Unmarshal(body, &issue)
}

// serveBoard answers one read of the Symphony command tracker.
func serveBoard(root string) error {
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
	paths, err := filepath.Glob(boardPath(root, "*"))
	if err != nil {
		return err
	}
	rows := []boardIssue{}
	for _, path := range paths {
		issue, err := readBoardIssue(path)
		if err != nil {
			return err
		}
		switch req.Method {
		case "fetch_issues_by_states":
			if slices.Contains(req.Params.StateNames, issue.State) {
				rows = append(rows, issue)
			}
		case "fetch_issues_by_ids":
			if slices.Contains(req.Params.IssueIDs, issue.ID) {
				rows = append(rows, issue)
			}
		default:
			return fmt.Errorf("unexpected tracker request %s", req.Method)
		}
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Version int          `json:"version"`
		Result  []boardIssue `json:"result"`
	}{1, rows})
}

// serveBoardAgent is a Codex app-server that follows the issue's plan. Its
// first prompt names the issue in its second word.
func serveBoardAgent(root string) error {
	type wire struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
	}
	out := json.NewEncoder(os.Stdout)
	thread, issue, turns := fmt.Sprintf("thread-%d", os.Getpid()), "", 0
	for scan := bufio.NewScanner(os.Stdin); scan.Scan(); {
		var req wire
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			return err
		}
		switch req.Method {
		case "initialized":
			continue
		case "initialize":
			if err := out.Encode(wire{ID: req.ID, Result: json.RawMessage(`{}`)}); err != nil {
				return err
			}
			continue
		case "thread/start", "thread/resume":
			var saved struct {
				ThreadID string `json:"threadId"`
			}
			if err := json.Unmarshal(req.Params, &saved); err != nil {
				return err
			}
			if saved.ThreadID != "" {
				thread = saved.ThreadID
			}
			if err := out.Encode(wire{ID: req.ID, Result: json.RawMessage(fmt.Sprintf(`{"thread":{"id":%q}}`, thread))}); err != nil {
				return err
			}
			continue
		case "turn/start":
		default:
			return fmt.Errorf("unexpected agent request %s", req.Method)
		}
		var params struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params.Input) != 1 {
			return fmt.Errorf("unexpected turn input %s", req.Params)
		}
		prompt := params.Input[0].Text
		if turns++; turns == 1 {
			words := strings.Fields(prompt)
			if len(words) < 2 {
				return fmt.Errorf("prompt %q names no issue", prompt)
			}
			issue = words[1]
		}
		turnID := fmt.Sprintf("turn-%d", turns)
		if err := out.Encode(wire{ID: req.ID, Result: json.RawMessage(fmt.Sprintf(`{"turn":{"id":%q,"status":"inProgress"}}`, turnID))}); err != nil {
			return err
		}
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := boardAppend(filepath.Join(dir, "turns"), "x"); err != nil {
			return err
		}
		plan := filepath.Join(root, "plan", issue)
		steps, _ := os.ReadFile(plan) // #nosec G304 G703 -- test-owned plan
		step, rest, _ := strings.Cut(string(steps), "\n")
		if err := os.WriteFile(plan, []byte(rest), 0o600); err != nil { // #nosec G703 -- test-owned plan
			return err
		}
		record, err := json.Marshal(boardTurn{PID: os.Getpid(), Issue: issue, Thread: thread, Dir: dir, Prompt: prompt})
		if err != nil {
			return err
		}
		if err := boardAppend(filepath.Join(root, "turns.jsonl"), string(record)+"\n"); err != nil {
			return err
		}
		status := `"status":"completed"`
		switch step {
		case "":
			continue // still working; the loop ends when the daemon closes stdin
		case "fail":
			status = `"status":"failed","error":{"message":"planned failure"}`
		case "finish":
			done, err := readBoardIssue(boardPath(root, issue))
			if err != nil {
				return err
			}
			done.State = "Done"
			if err := writeBoardIssue(root, done); err != nil {
				return err
			}
		}
		if err := out.Encode(wire{Method: "turn/completed", Params: json.RawMessage(fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,%s}}`, thread, turnID, status))}); err != nil {
			return err
		}
	}
	return nil
}

func boardAppend(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 G703 -- test-owned record
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
