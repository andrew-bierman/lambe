package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/ops"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// writeOfflineFakeGH installs a gh CLI that fails GraphQL and serves a fixed
// project item list, so the GitHub tracker exercises its item-list fallback
// without a live network or Dolt.
func writeOfflineFakeGH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := "In progress work\n\n<!-- lambe:metadata -->\n{\"lambe_owner\":\"lambe@host\"}\n<!-- /lambe:metadata -->\n"
	items := map[string]any{"items": []map[string]any{
		{
			"id": "PVTI_offline_207", "status": "In progress", "title": "Active claim", "url": "https://github.com/andrew-bierman/lambe/issues/207",
			"labels": []string{"lambe:claimed", "lambe:in-progress"}, "assignees": []string{},
			"content": map[string]any{
				"__typename": "Issue", "type": "Issue", "number": 207, "title": "Active claim", "body": body,
				"state": "OPEN", "url": "https://github.com/andrew-bierman/lambe/issues/207",
				"repository": "andrew-bierman/lambe", "createdAt": "2026-01-13T01:02:03Z", "updatedAt": "2026-01-13T01:02:03Z",
			},
		},
		{
			"id": "PVTI_offline_206", "status": "Todo", "title": "Open task", "url": "https://github.com/andrew-bierman/lambe/issues/206",
			"labels": []string{"backend"}, "assignees": []string{},
			"content": map[string]any{
				"__typename": "Issue", "type": "Issue", "number": 206, "title": "Open task", "body": "Open task body",
				"state": "OPEN", "url": "https://github.com/andrew-bierman/lambe/issues/206",
				"repository": "andrew-bierman/lambe", "createdAt": "2026-01-13T01:02:03Z", "updatedAt": "2026-01-13T01:02:03Z",
			},
		},
	}}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	itemsPath := filepath.Join(dir, "items.json")
	if err := os.WriteFile(itemsPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "gh-calls.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$1 $2" >> '%s'
case "$1 $2" in
  "api graphql") echo "no graphql in offline test" >&2; exit 1 ;;
  "project item-list") cat '%s' ;;
  "project field-list") echo '{"fields":[]}' ;;
  "project item-edit"|"project item-add"|"issue edit"|"issue comment"|"issue close"|"issue create") exit 0 ;;
  *) echo "unexpected fake gh: $*" >&2; exit 2 ;;
esac
`, logPath, itemsPath)
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil { // #nosec G306 -- private test fixture executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func TestGitHubProjectOfflineStatusClaimsReleaseAndEnqueue(t *testing.T) {
	writeOfflineFakeGH(t)
	t.Setenv("HOME", t.TempDir())
	stateDir, repoDir, gateDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(gateDir, "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(repoDir, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\nagent:\n  max_concurrent_agents: 2\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Trackers: []config.Tracker{{
			Name: "hq", Type: "github-project", Path: repoDir,
			Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
			StatusField: "Status", StatusTodo: "Todo", StatusInProgress: "In progress",
			StatusInReview: "In review", StatusNeedsHuman: "Needs Human", StatusDone: "Done",
		}},
		Workflows: []config.NamedWorkflow{{Name: "docs", Label: "route:docs", GateDir: gateDir, Path: workflow}},
	}

	// lambe status / offline state snapshot.
	var status strings.Builder
	if err := daemon.Status(&status, cfg, "host"); err != nil {
		t.Fatalf("daemon.Status: %v", err)
	}
	if !strings.Contains(status.String(), "andrew-bierman/lambe#207") {
		t.Errorf("status output missing active claim:\n%s", status.String())
	}

	// Seed one recorded orphaned claim for #207.
	dir := daemon.CheckpointDir(stateDir, cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"version":1,"phase":"legacy-blocked","issue":{"ID":"andrew-bierman/lambe#207","Assignee":"lambe@host"},"workflow":{"MaxTurns":1},"key":"andrew-bierman/lambe#207","workspace":"/nonexistent/workspace","blocked_since":"2026-11-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "claim.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := ops.New(ops.Options{
		Config: cfg, StateDir: stateDir, Machine: "host", Actor: "lambe@host", Version: "test",
	})
	defer svc.Close()
	ctx := context.Background()

	claims, err := svc.Claims(ctx)
	if err != nil {
		t.Fatalf("svc.Claims: %v", err)
	}
	if len(claims.Claims) != 1 || claims.Claims[0].Issue != "andrew-bierman/lambe#207" {
		t.Fatalf("claims = %+v, want one orphaned #207 claim", claims.Claims)
	}

	released, err := svc.ReleaseClaim(ctx, httpstate.ClaimReleaseRequest{Issue: "andrew-bierman/lambe#207", Force: true})
	if err != nil || !released.Released {
		t.Fatalf("svc.ReleaseClaim = %+v, %v", released, err)
	}

	out, err := svc.EnqueueLocal(ctx, "andrew-bierman/lambe#206", "docs", true)
	if err != nil {
		t.Fatalf("svc.EnqueueLocal: %v", err)
	}
	if !out.Response.Applied || !out.Response.WouldAddLabel || out.Plan.Workflow.Label != "route:docs" {
		t.Errorf("enqueue outcome = %+v (plan %+v)", out.Response, out.Plan)
	}
}

func countLogLines(t *testing.T, path, want string) int {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- temp test log file
	if err != nil {
		t.Fatalf("read gh call log: %v", err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == want {
			n++
		}
	}
	return n
}

func TestGitHubProjectStatusAndBuildReportSingleBoardRead(t *testing.T) {
	dir := writeOfflineFakeGH(t)
	logPath := filepath.Join(dir, "gh-calls.log")
	t.Setenv("HOME", t.TempDir())
	repoDir := t.TempDir()
	cfg := &config.Config{
		Trackers: []config.Tracker{{
			Name: "hq", Type: "github-project", Path: repoDir,
			Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
			StatusField: "Status", StatusTodo: "Todo", StatusInProgress: "In progress",
			StatusInReview: "In review", StatusNeedsHuman: "Needs Human", StatusDone: "Done",
		}},
	}

	// daemon.Status runs ListAttempts + 3 Dispatchable filters + orphan check,
	// all of which must share one board read via tracker.WithReadSnapshot.
	var status strings.Builder
	if err := daemon.Status(&status, cfg, "host"); err != nil {
		t.Fatalf("daemon.Status: %v", err)
	}
	if !strings.Contains(status.String(), "andrew-bierman/lambe#207") {
		t.Fatalf("status output missing active claim:\n%s", status.String())
	}
	if got := countLogLines(t, logPath, "project item-list"); got != 1 {
		t.Fatalf("daemon.Status item-list board reads = %d, want 1", got)
	}

	// daemon.BuildReport runs ListAttempts + 3 Dispatchable filters + QueueReadiness,
	// and must also perform exactly one board read.
	tr, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
		Actor: "lambe@host",
	})
	if err != nil {
		t.Fatalf("NewGitHubProject: %v", err)
	}
	rep, err := daemon.BuildReport(context.Background(), tr, nil, nil)
	if err != nil {
		t.Fatalf("daemon.BuildReport: %v", err)
	}
	if len(rep.Active) != 1 || len(rep.Queue) != 1 {
		t.Fatalf("BuildReport active=%d queue=%d, want 1/1", len(rep.Active), len(rep.Queue))
	}
	if rep.StatusCounts["In progress"] != 1 || rep.StatusCounts["Todo"] != 1 {
		t.Fatalf("BuildReport status counts = %+v, want In progress=1 Todo=1", rep.StatusCounts)
	}
	if got := countLogLines(t, logPath, "project item-list"); got != 2 {
		t.Fatalf("cumulative item-list board reads after Status+BuildReport = %d, want 2 (1 each)", got)
	}
}

func TestGitHubProjectReadQueueSingleBoardRead(t *testing.T) {
	dir := writeOfflineFakeGH(t)
	logPath := filepath.Join(dir, "gh-calls.log")
	t.Setenv("HOME", t.TempDir())
	repoDir := t.TempDir()
	cfg := &config.Config{
		Trackers: []config.Tracker{{
			Name: "hq", Type: "github-project", Path: repoDir,
			Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
			StatusField: "Status", StatusTodo: "Todo", StatusInProgress: "In progress",
			StatusInReview: "In review", StatusNeedsHuman: "Needs Human", StatusDone: "Done",
		}},
	}

	queue, err := daemon.ReadQueue(context.Background(), cfg, "lambe@host")
	if err != nil {
		t.Fatalf("daemon.ReadQueue: %v", err)
	}
	if queue.StatusCounts["In progress"] != 1 || queue.StatusCounts["Todo"] != 1 {
		t.Fatalf("ReadQueue status counts = %+v, want In progress=1 Todo=1", queue.StatusCounts)
	}
	if got := countLogLines(t, logPath, "project item-list"); got != 1 {
		t.Fatalf("ReadQueue item-list board reads = %d, want 1 shared read", got)
	}
}

type noopGate struct{}

func (noopGate) Evaluate(context.Context, symphony.GateRequest) (symphony.GateOutcome, error) {
	return symphony.GateOutcome{}, nil
}

type snapshotProbeRunner struct {
	tr        *tracker.GitHubProject
	done      chan struct{}
	workerErr error
}

func (r *snapshotProbeRunner) RunTurn(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
	// Background workers must NOT inherit the tick's read snapshot.
	_, r.workerErr = r.tr.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusInProgress}})
	close(r.done)
	return symphony.TurnResult{Exit: symphony.TurnSuccess, Settled: true, ThreadID: "th-" + req.SessionID}, nil
}

func TestGitHubProjectSymphonyTickMultiRouteSingleBoardRead(t *testing.T) {
	dir := writeOfflineFakeGH(t)
	logPath := filepath.Join(dir, "gh-calls.log")
	t.Setenv("HOME", t.TempDir())

	tr, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
		Actor: "lambe@host",
	})
	if err != nil {
		t.Fatalf("NewGitHubProject: %v", err)
	}

	wfDir := t.TempDir()
	wfPath := filepath.Join(wfDir, "WORKFLOW.md")
	if err := os.WriteFile(wfPath, []byte("---\nagent:\n  max_concurrent_agents: 2\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	loader, err := symphony.NewLoader(wfPath, func(string) (string, bool) { return "", false }, log)
	if err != nil {
		t.Fatal(err)
	}
	spaces := symphony.NewWorkspaceManager(filepath.Join(wfDir, "workspaces"), log)
	runner := &snapshotProbeRunner{tr: tr, done: make(chan struct{})}
	loop := symphony.NewLoop(tr, loader, runner, noopGate{}, spaces, log)
	// Three non-matching workflow routes simulate a multi-repo idle daemon cycle
	// (e.g. rex-status, hare, openmemory) followed by report refresh.
	loop.WorkflowRoutes = map[string]*symphony.Loader{
		"lambe:rex-status": loader,
		"lambe:hare":       loader,
		"lambe:openmemory": loader,
	}

	cycleCtx, release := tracker.WithReadSnapshotScope(context.Background())
	if err := loop.Tick(cycleCtx); err != nil {
		t.Fatalf("idle Tick: %v", err)
	}
	if _, err := daemon.BuildReport(cycleCtx, tr, nil, []string{"lambe:rex-status", "lambe:hare", "lambe:openmemory"}); err != nil {
		t.Fatalf("idle BuildReport: %v", err)
	}
	release()

	// All 3 WorkflowRoutes Dispatchable reads + BuildReport (ListAttempts +
	// 3 Dispatchable filters + QueueReadiness) must collapse into ONE board read.
	if got := countLogLines(t, logPath, "project item-list"); got != 1 {
		t.Fatalf("idle multi-route Tick + BuildReport board reads = %d, want 1", got)
	}

	// When a worker IS spawned during Tick, its context must detach from the
	// tick snapshot so its own reads bypass the tick's cache.
	loop.WorkflowRoutes = map[string]*symphony.Loader{
		"backend": loader,
	}
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("claim Tick: %v", err)
	}
	select {
	case <-runner.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for spawned worker turn")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := loop.Close(closeCtx); err != nil {
		t.Fatalf("loop.Close: %v", err)
	}
	if runner.workerErr != nil {
		t.Fatalf("worker Dispatchable: %v", runner.workerErr)
	}
	// Tick candidate read (1) + Claim fresh read (1) + detached worker read (1) >= 4 cumulative reads.
	if got := countLogLines(t, logPath, "project item-list"); got < 4 {
		t.Fatalf("cumulative board reads after claim + detached worker = %d, want >= 4", got)
	}
}
