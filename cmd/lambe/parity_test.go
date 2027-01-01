package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

type cliLiveStub struct {
	identity    httpstate.Daemon
	snapshot    httpstate.Snapshot
	queue       httpstate.Queue
	history     httpstate.History
	issues      map[string]httpstate.IssueState
	config      httpstate.ConfigSummaryDTO
	claims      []httpstate.OrphanClaim
	refreshes   atomic.Int32
	lastIdemp   string
	lastSpawn   httpstate.RunSpawnRequest
	lastCancel  httpstate.RunCancelRequest
	lastRelease httpstate.ClaimReleaseRequest
}

func (s *cliLiveStub) Snapshot() httpstate.Snapshot { return s.snapshot }
func (s *cliLiveStub) Queue() httpstate.Queue       { return s.queue }
func (s *cliLiveStub) History() httpstate.History   { return s.history }
func (s *cliLiveStub) Identity() httpstate.Daemon   { return s.identity }
func (s *cliLiveStub) Refresh() bool                { return s.refreshes.Add(1) == 1 }

func (s *cliLiveStub) Issue(id string) (httpstate.IssueState, bool) {
	st, ok := s.issues[id]
	return st, ok
}

func (s *cliLiveStub) Config(context.Context) (httpstate.ConfigSummaryDTO, error) {
	return s.config, nil
}

func (s *cliLiveStub) Claims(context.Context) ([]httpstate.OrphanClaim, time.Time, error) {
	return s.claims, time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), nil
}

func (s *cliLiveStub) ReleaseClaim(_ context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	s.lastRelease = req
	return httpstate.ClaimReleaseResponse{Issue: req.Issue, Released: true, Forced: req.Force}, nil
}

func (s *cliLiveStub) Enqueue(_ context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	s.lastIdemp = key
	return httpstate.EnqueueResponse{
		Issue:         req.Issue,
		Workflow:      req.Workflow,
		ReceiptID:     "rcpt-" + key,
		Applied:       req.DryRun != nil && !*req.DryRun,
		WouldAddLabel: true,
	}, nil
}

func (s *cliLiveStub) SpawnRun(_ context.Context, req httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error) {
	s.lastSpawn = req
	s.issues[req.IssueID] = httpstate.IssueState{ID: req.IssueID, State: "pending", Attempt: 1}
	return httpstate.RunSpawnResponse{Handle: req.IssueID, IssueID: req.IssueID, Status: "pending"}, nil
}

func (s *cliLiveStub) CancelRun(_ context.Context, req httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error) {
	s.lastCancel = req
	return httpstate.RunCancelResponse{Handle: req.Handle, State: "canceled", Outcome: "canceled by caller"}, nil
}

func TestParityCommandsHelpAndUsageExitCodes(t *testing.T) {
	for _, args := range [][]string{
		{"queue", "--help"},
		{"history", "--help"},
		{"issue", "--help"},
		{"refresh", "--help"},
		{"runs", "--help"},
		{"runs", "list", "--help"},
		{"runs", "status", "--help"},
		{"runs", "output", "--help"},
		{"runs", "spawn", "--help"},
		{"runs", "cancel", "--help"},
	} {
		code, out, errs := run(t, args...)
		if code != 0 || errs != "" || !strings.Contains(out, "examples:") {
			t.Errorf("%v: code=%d stderr=%q stdout=%q", args, code, errs, out)
		}
	}
	for _, args := range [][]string{
		{"queue", "extra"},
		{"history", "extra"},
		{"issue"},
		{"refresh", "extra"},
		{"runs"},
		{"runs", "bogus"},
		{"runs", "list", "extra"},
		{"runs", "status"},
		{"runs", "output"},
		{"runs", "spawn"},
		{"runs", "cancel"},
		{"enqueue", "--workflow", "Repo", "--idempotency-key", "k1", "T-1"},
	} {
		code, out, _ := run(t, args...)
		if code != exitUsage || out != "" {
			t.Errorf("%v: code=%d stdout=%q, want exit 2 and empty stdout", args, code, out)
		}
	}
}

func TestParityCLIJSONAgainstLiveStateAPI(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".beads"), 0o750); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(repoDir, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\n---\nWork {{ issue }}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, "lambe.yaml")
	cfgYAML := "harness: claude\n" +
		"trackers:\n  - name: local\n    type: repo\n    path: " + quoteYAML(repoDir) + "\n" +
		"workflows:\n  - name: Repo\n    label: lambe:repo\n    path: " + quoteYAML(workflow) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("LAMBE_CONFIG", cfgPath)
	t.Setenv("LAMBE_STATE_DIR", stateDir)

	cfg, err := config.Load(config.Options{File: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	src := &cliLiveStub{
		identity: httpstate.Daemon{PID: 4242, Machine: "box", Actor: "lambe@box", Version: "v1.2.3", ConfigPath: cfgPath},
		snapshot: httpstate.Snapshot{
			Runs:   []httpstate.Run{{Issue: "T-1", State: "running", Phase: "running", Attempt: 2}},
			TickAt: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		},
		queue: httpstate.Queue{
			Rows:         []httpstate.QueueRow{{ID: "Q-1", Title: "ready task"}},
			StatusCounts: map[string]int{"Todo": 2, "Done": 1},
		},
		history: httpstate.History{
			Runs: []httpstate.HistoryRun{{Issue: "H-1", Phase: "stopped: gate green", Attempt: 1}},
		},
		issues: map[string]httpstate.IssueState{
			"T-1": {ID: "T-1", State: "running", Phase: "gating", Attempt: 2, Tail: "hello tail"},
		},
		config: httpstate.ConfigSummaryDTO{
			Machine:   "box",
			Harness:   "claude",
			Trackers:  []httpstate.ConfigTrackerDTO{{Name: "local", Type: "repo", Path: repoDir}},
			Workflows: []httpstate.ConfigWorkflowDTO{{Name: "Repo", Label: "lambe:repo", Path: workflow}},
		},
		claims: []httpstate.OrphanClaim{{Issue: "O-1", Owner: "lambe@box", Reason: "legacy-blocked"}},
	}

	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	const testToken = "cli-parity-fixture" //nolint:gosec // G101: test fixture placeholder, not a credential
	srv := httpstate.New(src, ln)
	srv.Wrap(httpstate.BearerAuth(testToken, "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()

	instance := strings.TrimSuffix(daemon.InstanceLockName(cfg), ".lock")
	if err := daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(stateDir, cfg), daemon.StateAPIDescriptor{
		SchemaVersion: daemon.StateAPIDescriptorSchemaVersion,
		Instance:      instance,
		Addr:          srv.Addr().String(),
		BearerToken:   testToken,
		PID:           os.Getpid(),
		Version:       "v1.2.3",
		ConfigPath:    cfgPath,
		StartedAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	execJSON := func(into any, args ...string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := execute(args, strings.NewReader(""), &out, &errb)
		if code != 0 {
			t.Fatalf("%v exited %d: stderr=%q stdout=%q", args, code, errb.String(), out.String())
		}
		if strings.Contains(out.String(), testToken) || strings.Contains(errb.String(), testToken) {
			t.Fatalf("%v leaked bearer token", args)
		}
		if err := json.Unmarshal(out.Bytes(), into); err != nil {
			t.Fatalf("%v invalid JSON %q: %v", args, out.String(), err)
		}
	}

	var snap httpstate.SnapshotResponse
	execJSON(&snap, "status", "--live", "--json")
	if snap.Daemon.PID != 4242 || len(snap.Runs) != 1 || snap.Runs[0].Issue != "T-1" {
		t.Fatalf("status --live --json = %+v", snap)
	}

	var queue httpstate.QueueResponse
	execJSON(&queue, "queue", "--json")
	if len(queue.Rows) != 1 || queue.Rows[0].ID != "Q-1" || queue.StatusCounts["Todo"] != 2 {
		t.Fatalf("queue --json = %+v", queue)
	}

	var hist httpstate.HistoryResponse
	execJSON(&hist, "history", "--json")
	if len(hist.Runs) != 1 || hist.Runs[0].Issue != "H-1" {
		t.Fatalf("history --json = %+v", hist)
	}

	var iss httpstate.IssueResponse
	execJSON(&iss, "issue", "--json", "T-1")
	if iss.Issue != "T-1" || iss.Phase != "gating" || iss.Tail != "hello tail" {
		t.Fatalf("issue --json = %+v", iss)
	}

	var ref httpstate.RefreshResponse
	execJSON(&ref, "refresh", "--json")
	if !ref.Accepted || !ref.Queued || src.refreshes.Load() != 1 {
		t.Fatalf("refresh --json = %+v", ref)
	}

	var claims httpstate.ClaimsResponse
	execJSON(&claims, "claims", "list", "--json")
	if len(claims.Claims) != 1 || claims.Claims[0].Issue != "O-1" {
		t.Fatalf("claims list --json = %+v", claims)
	}

	var rel httpstate.ClaimReleaseResponse
	execJSON(&rel, "claims", "release", "--force", "--json", "O-1")
	if !rel.Released || !rel.Forced || src.lastRelease.Issue != "O-1" {
		t.Fatalf("claims release --json = %+v", rel)
	}

	var enq httpstate.EnqueueResponse
	execJSON(&enq, "enqueue", "--workflow", "Repo", "--apply", "--idempotency-key", "cli-k1", "--json", "Q-1")
	if !enq.Applied || enq.ReceiptID != "rcpt-cli-k1" || src.lastIdemp != "cli-k1" {
		t.Fatalf("enqueue --idempotency-key --json = %+v", enq)
	}

	var list cliRunList
	execJSON(&list, "runs", "list", "--json")
	if len(list.Runs) != 1 || list.Runs[0].Handle != "T-1" {
		t.Fatalf("runs list --json = %+v", list)
	}

	var st cliRunStatus
	execJSON(&st, "runs", "status", "--json", "T-1")
	if st.Handle != "T-1" || st.State != "running" {
		t.Fatalf("runs status --json = %+v", st)
	}

	var outRes cliRunOutput
	execJSON(&outRes, "runs", "output", "--json", "T-1")
	if outRes.Handle != "T-1" || outRes.Tail != "hello tail" {
		t.Fatalf("runs output --json = %+v", outRes)
	}

	var sp cliRunSpawn
	execJSON(&sp, "runs", "spawn", "--prompt", "do it", "--json", "S-1")
	if sp.Handle != "S-1" || sp.Status != "pending" || src.lastSpawn.Prompt != "do it" {
		t.Fatalf("runs spawn --json = %+v", sp)
	}

	var can cliRunCancel
	execJSON(&can, "runs", "cancel", "--json", "S-1")
	if can.Handle != "S-1" || can.State != "canceled" {
		t.Fatalf("runs cancel --json = %+v", can)
	}

	var cfgInfo configInfo
	execJSON(&cfgInfo, "config", "show", "--json")
	if cfgInfo.Config == nil || cfgInfo.Config.Harness != "claude" || len(cfgInfo.Config.Workflows) != 1 {
		t.Fatalf("config show --json = %+v", cfgInfo)
	}
}

func TestServiceStatusJSON(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	f := &fakeSys{reply: func(_ string, args []string) (string, error) {
		if len(args) > 1 && args[1] == "is-active" {
			return "active\n", nil
		}
		return "", nil
	}}
	if err := runService([]string{"install", "-config", writeConfig(t)}, f.env("linux", home), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runService([]string{"status", "--json"}, f.env("linux", home), &out); err != nil {
		t.Fatalf("service status --json: %v", err)
	}
	var got serviceStatusInfo
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid json %q: %v", out.String(), err)
	}
	if got.Manager != "systemd" || !got.Installed || !got.Queried || !got.Running {
		t.Fatalf("service status = %+v", got)
	}
	// Missing service still emits valid JSON and exits non-zero.
	out.Reset()
	if err := runService([]string{"status", "--json"}, (&fakeSys{}).env("linux", t.TempDir()), &out); err == nil {
		t.Fatal("missing service status --json should fail")
	}
	var missing serviceStatusInfo
	if err := json.Unmarshal(out.Bytes(), &missing); err != nil || missing.Installed || missing.Running {
		t.Fatalf("missing service json = %q (%+v, %v)", out.String(), missing, err)
	}
	if err := runService([]string{"install", "--json", "--dry-run"}, f.env("linux", home), &bytes.Buffer{}); readExitCode(err) != exitUsage {
		t.Fatalf("install --json should be usage error, got: %v", err)
	}
}
