package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

type enqueueTestTracker struct {
	*fakeTracker
	writes   int
	failOnce bool
}

func (tr *enqueueTestTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	if !slices.Equal(q.Statuses, []tracker.Status{tracker.StatusReady}) {
		return tr.fakeTracker.Dispatchable(ctx, q)
	}
	q.Statuses = []tracker.Status{tracker.StatusOpen}
	issues, err := tr.fakeTracker.Dispatchable(ctx, q)
	return slices.DeleteFunc(issues, func(issue tracker.Issue) bool {
		return issue.Assignee != "" || !slices.Contains(issue.Labels, "lambe:repo")
	}), err
}

func (tr *enqueueTestTracker) AddWorkflowLabelWithReceipt(_ context.Context, id, label, receipt string) error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	issue := tr.issues[id]
	issue.Labels = append(issue.Labels, label)
	issue.Metadata = map[string]string{"receipt": receipt}
	tr.issues[id] = issue
	tr.writes++
	if tr.failOnce {
		tr.failOnce = false
		return errors.New("tracker reply lost")
	}
	return nil
}

func (tr *enqueueTestTracker) HasEnqueueReceipt(_ context.Context, id, receipt string) (bool, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.issues[id].Metadata["receipt"] == receipt, nil
}

func TestEnqueueAPIReplaysAfterLostReplyAndRestart(t *testing.T) {
	t.Parallel()
	stateDir, repoDir, gateDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(gateDir, "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(repoDir, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\nagent:\n  max_concurrent_agents: 2\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := stateAPIConfig(repoDir, true)
	cfg.Supervisor.TickSeconds = 1
	cfg.Workflows = []config.NamedWorkflow{{Name: "Repo tasks", Label: "lambe:repo", GateDir: gateDir, Path: workflow}}
	tr := &enqueueTestTracker{fakeTracker: newFakeTracker(), failOnce: true}
	tr.issues["enq-1"] = tracker.Issue{ID: "enq-1", Title: "Test", Status: tracker.StatusOpen}
	opts := testDaemonOptions(stateDir, cfg, nil)
	opts.WorkflowPath = workflow
	started := make(chan string, 2)
	opts.Wire = func(a *Assembly) error {
		a.Trackers = []tracker.Tracker{tr}
		a.Runner = daemonTurnFunc(func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
			started <- req.Issue.ID
			<-ctx.Done()
			return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
		})
		return nil
	}
	stop, done := startTestDaemon(t, opts)
	desc := waitForDescriptor(t, StateAPIPath(stateDir, cfg), 10*time.Second)
	send := func(wantStatus int, descriptor StateAPIDescriptor, token, key, body string) httpstate.EnqueueResponse {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+descriptor.Addr+"/api/v1/enqueue", strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return httpstate.EnqueueResponse{}
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		req.Close = true
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return httpstate.EnqueueResponse{}
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != wantStatus {
			t.Errorf("HTTP status = %d, want %d", resp.StatusCode, wantStatus)
		}
		var got httpstate.EnqueueResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Error(err)
			return httpstate.EnqueueResponse{}
		}
		return got
	}
	const preview = `{"issue":"enq-1","workflow":"Repo tasks"}`
	const apply = `{"issue":"enq-1","workflow":"Repo tasks","dry_run":false}`
	send(http.StatusUnauthorized, desc, "", "event-1", apply)
	send(http.StatusBadRequest, desc, desc.BearerToken, "", apply)
	before := send(http.StatusOK, desc, desc.BearerToken, "", preview)
	if before.Applied || before.ReceiptID != "" || !before.WouldAddLabel {
		t.Fatalf("preview = %+v", before)
	}
	send(http.StatusServiceUnavailable, desc, desc.BearerToken, "event-1", apply)
	select {
	case issue := <-started:
		if issue != "enq-1" {
			t.Fatalf("worker started for %q", issue)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("polling did not dispatch the enqueued Bead")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
	tr.mu.Lock()
	issue := tr.issues["enq-1"]
	issue.Assignee = "already claimed"
	issue.Status = tracker.StatusInProgress
	tr.issues[issue.ID] = issue
	tr.mu.Unlock()
	stopAgain, doneAgain := startTestDaemon(t, opts)
	t.Cleanup(func() {
		stopAgain()
		select {
		case err := <-doneAgain:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("restarted daemon did not stop")
		}
	})
	desc = waitForDescriptor(t, StateAPIPath(stateDir, cfg), 10*time.Second)
	first := send(http.StatusOK, desc, desc.BearerToken, "event-1", apply)
	if !first.Applied || first.ReceiptID == "" || !first.WouldAddLabel {
		t.Fatalf("recovered = %+v", first)
	}

	var replies [2]httpstate.EnqueueResponse
	var callers sync.WaitGroup
	for i := range replies {
		callers.Go(func() {
			replies[i] = send(http.StatusOK, desc, desc.BearerToken, "event-1", apply)
		})
	}
	callers.Wait()
	for _, replay := range replies {
		if replay != first {
			t.Errorf("replay = %+v, want %+v", replay, first)
		}
	}
	send(http.StatusConflict, desc, desc.BearerToken, "event-1", `{"issue":"enq-2","workflow":"Repo tasks","dry_run":false}`)
	select {
	case issue := <-started:
		t.Errorf("duplicate request started another worker for %q", issue)
	case <-time.After(1200 * time.Millisecond):
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.writes != 1 {
		t.Errorf("tracker writes = %d, want 1", tr.writes)
	}
}
