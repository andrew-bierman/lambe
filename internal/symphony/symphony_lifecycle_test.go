package symphony

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type nativeStateTracker struct{ *fakeTracker }

func (tr nativeStateTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	if len(q.IDs) != 0 {
		return tr.fakeTracker.Dispatchable(ctx, q)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	states := make([]tracker.State, 0, len(q.Statuses))
	for _, state := range q.Statuses {
		states = append(states, tracker.State(state))
	}
	var result []tracker.Issue
	for _, issue := range tr.issues {
		if stateContains(states, issue.State) {
			result = append(result, issue)
		}
	}
	return result, nil
}

func enableSymphonyFixture(f *fixture) {
	f.loop.SymphonyProfile = true
	f.loop.ActiveStates = []tracker.State{"Todo", "Doing"}
	f.loop.TerminalStates = []tracker.State{"Done"}
	f.loop.Tracker = nativeStateTracker{f.tr}
	f.tr.issues["i-1"] = tracker.Issue{
		ID: "i-1", Identifier: "PROJECT/1", Title: "Build the feature",
		State: "Todo", Dispatchable: true,
	}
}

func TestSymphonyContinuesSettledTurnsInWorkerAndRetriesAfterTurnLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", settle, settle, settle)
	enableSymphonyFixture(f)
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.loop.ContinuationDelay = time.Second
	if err := os.WriteFile(f.wfPath, []byte(`---
agent:
  max_turns: 2
hooks:
  before_run: echo before >> hooks
  after_run: echo after >> hooks
---
Work on {{ issue.identifier }}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loader.Reload(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := f.runner.recorded()
	if len(calls) != 2 || calls[1].Turn != 2 || calls[1].ThreadID != "th-i-1" ||
		!strings.Contains(calls[1].Prompt, "still active") {
		t.Fatalf("continuation calls = %+v", calls)
	}
	if len(f.gate.calls) != 0 {
		t.Fatal("the gate-free profile ran a Lambe gate")
	}
	key := symphonyWorkspaceKey("PROJECT/1", "i-1")
	if filepath.Base(calls[0].Workspace) != key || !strings.HasPrefix(key, "PROJECT_1_") {
		t.Fatalf("workspace uses the wrong key: %q", calls[0].Workspace)
	}
	hooks, err := os.ReadFile(filepath.Join(calls[0].Workspace, "hooks"))
	if err != nil || string(hooks) != "before\nafter\n" {
		t.Fatalf("hooks = %q, %v", hooks, err)
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil || saved.Key != key || saved.Turn != 0 || saved.Thread != "" ||
		saved.Attempt != 1 || saved.Retry == nil || saved.Retry.Kind != RetryContinuation ||
		saved.Retry.At.Before(started.Add(time.Second)) {
		t.Fatalf("normal worker exit checkpoint = %+v, %v", saved, err)
	}
	if err := os.WriteFile(f.wfPath, []byte("---\nagent:\n  max_turns: 1\n---\nUpdated workflow"), 0o600); err != nil {
		t.Fatal(err)
	}
	retry := *saved.Retry
	retry.At = time.Now()
	f.loop.retries.Add(retry)
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls = f.runner.recorded()
	if len(calls) != 3 || calls[2].Prompt != "Updated workflow" || calls[2].ThreadID != "" {
		t.Fatalf("new worker did not use the reloaded workflow and a new thread: %+v", calls)
	}
}

func TestSymphonyReconciliationPreservesNonterminalWorkspaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state  string
		dispatchable bool
		missing      bool
		wantRemoved  bool
	}{
		{name: "missing", missing: true},
		{name: "inactive", state: "Paused", dispatchable: true},
		{name: "unroutable", state: "Doing"},
		{name: "terminal", state: " Done ", wantRemoved: true},
	} {
		for _, phase := range []string{"active", "retry"} {
			t.Run(tc.name+"/"+phase, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t, "work {{ issue }}", failTurn)
				enableSymphonyFixture(f)
				if phase == "active" && tc.wantRemoved {
					body := "---\nhooks:\n  after_run: touch ../after-cancel\n---\nwork {{ issue.title }}"
					if err := os.WriteFile(f.wfPath, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := f.loader.Reload(); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "active" {
					started := make(chan struct{})
					f.loop.Runner = turnFunc(func(ctx context.Context, _ TurnRequest) (TurnResult, error) {
						close(started)
						<-ctx.Done()
						return TurnResult{Exit: TurnCanceled}, ctx.Err()
					})
					if err := f.loop.Loop.Tick(t.Context()); err != nil {
						t.Fatal(err)
					}
					select {
					case <-started:
					case <-time.After(time.Second):
						t.Fatal("worker did not start")
					}
				} else if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.tr.mu.Lock()
				issue := f.tr.issues["i-1"]
				if tc.missing {
					delete(f.tr.issues, "i-1")
				} else {
					issue.State, issue.Dispatchable = tracker.State(tc.state), tc.dispatchable
					f.tr.issues["i-1"] = issue
				}
				f.tr.mu.Unlock()
				if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				if phase == "active" && tc.wantRemoved {
					if _, err := os.Stat(filepath.Join(f.spaces.Root, "after-cancel")); err != nil {
						t.Fatalf("after_run was skipped for an interrupted worker: %v", err)
					}
				}
				workspace := f.workspaceDir(f.loop.workspaceKey(issue))
				if _, err := os.Stat(workspace); (tc.wantRemoved && !os.IsNotExist(err)) || (!tc.wantRemoved && err != nil) {
					t.Errorf("workspace %s stat = %v, removed should be %v", workspace, err, tc.wantRemoved)
				}
				if issue, _ := f.tr.get("i-1"); issue.Assignee != "" {
					t.Errorf("claim was not released: %+v", issue)
				}
			})
		}
	}
}

func TestSymphonyStartupSweepsOnlyTerminalNativeIdentifiers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "body")
	enableSymphonyFixture(f)
	f.tr.issues["closed"] = tracker.Issue{ID: "closed", Identifier: "PROJECT/2", Title: "Old work", State: "Done"}
	for _, key := range []string{symphonyWorkspaceKey("PROJECT/1", "i-1"), symphonyWorkspaceKey("PROJECT/2", "closed"), "closed"} {
		if _, err := f.spaces.Ensure(t.Context(), key, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.loop.SweepTerminalWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.workspaceDir(symphonyWorkspaceKey("PROJECT/2", "closed"))); !os.IsNotExist(err) {
		t.Fatalf("terminal workspace retained: %v", err)
	}
	for _, key := range []string{symphonyWorkspaceKey("PROJECT/1", "i-1"), "closed"} {
		if _, err := os.Stat(f.workspaceDir(key)); err != nil {
			t.Errorf("unrelated workspace %s touched: %v", key, err)
		}
	}
}

func TestSymphonyTerminalSweepDoesNotCrossOpaqueIssueIDs(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "body")
	enableSymphonyFixture(f)
	active := f.tr.issues["i-1"]
	closed := tracker.Issue{ID: "different-issue", Identifier: active.Identifier, Title: "Old work", State: "Done"}
	f.tr.issues[closed.ID] = closed
	liveKey, terminalKey := f.loop.workspaceKey(active), f.loop.workspaceKey(closed)
	if strings.EqualFold(liveKey, terminalKey) {
		t.Fatalf("distinct issues alias at %q and %q", liveKey, terminalKey)
	}
	for _, key := range []string{liveKey, terminalKey} {
		if _, err := f.spaces.Ensure(t.Context(), key, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.loop.SweepTerminalWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.workspaceDir(terminalKey)); !os.IsNotExist(err) {
		t.Fatalf("terminal workspace retained: %v", err)
	}
	if _, err := os.Stat(f.workspaceDir(liveKey)); err != nil {
		t.Fatalf("active issue with the same identifier was affected: %v", err)
	}
}

func TestSymphonyBlocksNewDispatchWhileWorkflowIsInvalid(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "Original {{ issue.title }}", failTurn)
	enableSymphonyFixture(f)
	original := f.loader.Current().Revision
	if err := os.WriteFile(f.wfPath, []byte("---\nagent: invalid\n---\nnew"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loop.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "preflight") {
		t.Fatalf("invalid current workflow error = %v", err)
	}
	if issue, _ := f.tr.get("i-1"); issue.Assignee != "" {
		t.Fatal("invalid workflow allowed dispatch")
	}
	if f.loader.Current().Revision != original {
		t.Fatal("invalid workflow replaced the last-good configuration")
	}
	if err := os.WriteFile(f.wfPath, []byte("---\n---\nUpdated {{ issue.title }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := f.runner.recorded()
	if len(calls) != 1 || !strings.HasPrefix(calls[0].Prompt, "Updated") {
		t.Fatalf("dispatch did not resume with the valid workflow: %+v", calls)
	}
}

func TestSymphonyFailureIncrementsContinuationRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", settle, failTurn, settle)
	enableSymphonyFixture(f)
	body := "---\nagent:\n  max_turns: 1\n---\n{% if attempt == nil %}initial{% else %}retry {{ attempt }}{% endif %}"
	if err := os.WriteFile(f.wfPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loader.Reload(); err != nil {
		t.Fatal(err)
	}
	var failureNumber int
	f.loop.FailureDelay = func(attempt int) time.Duration {
		failureNumber = attempt
		return 0
	}
	for range 3 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.runner.recorded()
	if len(calls) != 3 || calls[0].Prompt != "initial" || calls[1].Prompt != "retry 1" || calls[2].Prompt != "retry 2" || failureNumber != 2 {
		t.Fatalf("retry prompts = %+v, backoff ordinal = %d", calls, failureNumber)
	}
}
