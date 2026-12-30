package ops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/stateapi"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

type stubLiveSource struct {
	identity     httpstate.Daemon
	snapshot     httpstate.Snapshot
	queue        httpstate.Queue
	history      httpstate.History
	issues       map[string]httpstate.IssueState
	config       httpstate.ConfigSummaryDTO
	claims       []httpstate.OrphanClaim
	refreshCount atomic.Int32
	lastRelease  httpstate.ClaimReleaseRequest
	lastEnqueue  httpstate.EnqueueRequest
	lastIdempKey string
	lastSpawn    httpstate.RunSpawnRequest
	lastCancel   httpstate.RunCancelRequest
}

func (s *stubLiveSource) Snapshot() httpstate.Snapshot { return s.snapshot }
func (s *stubLiveSource) Queue() httpstate.Queue       { return s.queue }
func (s *stubLiveSource) History() httpstate.History   { return s.history }
func (s *stubLiveSource) Identity() httpstate.Daemon   { return s.identity }
func (s *stubLiveSource) Refresh() bool                { return s.refreshCount.Add(1) == 1 }

func (s *stubLiveSource) Issue(id string) (httpstate.IssueState, bool) {
	st, ok := s.issues[id]
	return st, ok
}

func (s *stubLiveSource) Config(context.Context) (httpstate.ConfigSummaryDTO, error) {
	return s.config, nil
}

func (s *stubLiveSource) Claims(context.Context) ([]httpstate.OrphanClaim, time.Time, error) {
	return s.claims, time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), nil
}

func (s *stubLiveSource) ReleaseClaim(_ context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	s.lastRelease = req
	return httpstate.ClaimReleaseResponse{Issue: req.Issue, Released: true, Forced: req.Force}, nil
}

func (s *stubLiveSource) Enqueue(_ context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	s.lastEnqueue = req
	s.lastIdempKey = key
	return httpstate.EnqueueResponse{
		Issue:         req.Issue,
		Workflow:      req.Workflow,
		ReceiptID:     "rcpt-" + key,
		Applied:       req.DryRun != nil && !*req.DryRun,
		WouldAddLabel: true,
	}, nil
}

func (s *stubLiveSource) SpawnRun(_ context.Context, req httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error) {
	s.lastSpawn = req
	return httpstate.RunSpawnResponse{Handle: req.IssueID, IssueID: req.IssueID, Status: "pending"}, nil
}

func (s *stubLiveSource) CancelRun(_ context.Context, req httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error) {
	s.lastCancel = req
	return httpstate.RunCancelResponse{Handle: req.Handle, State: "canceled", Outcome: "canceled by caller"}, nil
}

func startLiveStub(t *testing.T, stateDir string, cfg *config.Config, src httpstate.StateSource) string {
	t.Helper()
	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	const testToken = "ops-test-fixture"
	srv := httpstate.New(src, ln)
	srv.Wrap(httpstate.BearerAuth(testToken, "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()

	instance := strings.TrimSuffix(daemon.InstanceLockName(cfg), ".lock")
	desc := daemon.StateAPIDescriptor{
		SchemaVersion: daemon.StateAPIDescriptorSchemaVersion,
		Instance:      instance,
		Addr:          srv.Addr().String(),
		BearerToken:   testToken,
		PID:           os.Getpid(),
		Version:       "v1.0.0",
		StartedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if err := daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(stateDir, cfg), desc); err != nil {
		t.Fatal(err)
	}
	return testToken
}

func TestServiceProxiesLiveDaemonAcrossAllOperations(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	cfg := &config.Config{
		Harness:  "claude",
		Trackers: []config.Tracker{{Name: "local", Type: "repo", Path: repoDir}},
		Workflows: []config.NamedWorkflow{
			{Name: "Repo", Label: "lambe:repo", Path: filepath.Join(repoDir, "WORKFLOW.md")},
		},
	}
	src := &stubLiveSource{
		identity: httpstate.Daemon{PID: 99, Machine: "livebox", Actor: "lambe@livebox", Version: "v1.0.0"},
		snapshot: httpstate.Snapshot{
			Runs: []httpstate.Run{{Issue: "L-1", State: "running", Phase: "running", Attempt: 2}},
		},
		queue: httpstate.Queue{
			Rows: []httpstate.QueueRow{{ID: "Q-1", Title: "ready task"}},
		},
		history: httpstate.History{
			Runs: []httpstate.HistoryRun{{Issue: "H-1", Phase: "stopped: gate green", Attempt: 1}},
		},
		issues: map[string]httpstate.IssueState{
			"L-1": {ID: "L-1", State: "running", Phase: "gating", Attempt: 2, Tail: "live output line"},
		},
		config: httpstate.ConfigSummaryDTO{
			Machine:   "livebox",
			Harness:   "claude",
			Trackers:  []httpstate.ConfigTrackerDTO{{Name: "local", Type: "repo", Path: repoDir}},
			Workflows: []httpstate.ConfigWorkflowDTO{{Name: "Repo", Label: "lambe:repo", Path: filepath.Join(repoDir, "WORKFLOW.md")}},
		},
		claims: []httpstate.OrphanClaim{{Issue: "O-1", Owner: "lambe@livebox", Reason: "legacy-blocked"}},
	}
	token := startLiveStub(t, stateDir, cfg, src)

	svc := New(Options{
		Config:         cfg,
		StateDir:       stateDir,
		StateDirSource: daemon.StateDirEnv,
		Machine:        "livebox",
		Actor:          "lambe@livebox",
		Version:        "v1.0.0",
	})
	defer svc.Close()
	ctx := t.Context()

	snap, err := svc.State(ctx)
	if err != nil || snap.Daemon.PID != 99 || len(snap.Runs) != 1 || snap.Runs[0].Issue != "L-1" {
		t.Fatalf("State = %+v, err=%v", snap, err)
	}
	q, err := svc.Queue(ctx)
	if err != nil || len(q.Rows) != 1 || q.Rows[0].ID != "Q-1" {
		t.Fatalf("Queue = %+v, err=%v", q, err)
	}
	h, err := svc.History(ctx)
	if err != nil || len(h.Runs) != 1 || h.Runs[0].Issue != "H-1" {
		t.Fatalf("History = %+v, err=%v", h, err)
	}
	iss, err := svc.Issue(ctx, "L-1")
	if err != nil || iss.Issue != "L-1" || iss.Phase != "gating" || iss.Tail != "live output line" {
		t.Fatalf("Issue = %+v, err=%v", iss, err)
	}
	if _, err := svc.Issue(ctx, "MISSING"); err == nil || !strings.Contains(err.Error(), "MISSING") {
		t.Fatalf("missing live issue should surface 404, got: %v", err)
	}
	gotCfg, err := svc.Config(ctx)
	if err != nil || gotCfg.Config.Harness != "claude" {
		t.Fatalf("Config = %+v, err=%v", gotCfg, err)
	}
	claims, err := svc.Claims(ctx)
	if err != nil || len(claims.Claims) != 1 || claims.Claims[0].Issue != "O-1" {
		t.Fatalf("Claims = %+v, err=%v", claims, err)
	}
	rel, err := svc.ReleaseClaim(ctx, httpstate.ClaimReleaseRequest{Issue: "O-1", Force: true})
	if err != nil || !rel.Released || !src.lastRelease.Force {
		t.Fatalf("ReleaseClaim = %+v, err=%v", rel, err)
	}
	ref, err := svc.Refresh(ctx)
	if err != nil || !ref.Accepted || !ref.Queued {
		t.Fatalf("Refresh = %+v, err=%v", ref, err)
	}
	dryRun := false
	enq, err := svc.Enqueue(ctx, httpstate.EnqueueRequest{Issue: "Q-1", Workflow: "Repo", DryRun: &dryRun}, "ev-9")
	if err != nil || !enq.Applied || enq.ReceiptID != "rcpt-ev-9" {
		t.Fatalf("Enqueue = %+v, err=%v", enq, err)
	}
	inst, err := svc.Instances(ctx)
	if err != nil || len(inst.Descriptors) != 1 {
		t.Fatalf("Instances = %+v, err=%v", inst, err)
	}
	rawInst, _ := json.Marshal(inst)
	if strings.Contains(string(rawInst), token) {
		t.Fatal("Instances leaked bearer token")
	}

	// mcp.Control proxies through the live daemon too!
	runs, err := svc.ListRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].IssueID != "L-1" {
		t.Fatalf("ListRuns = %+v, err=%v", runs, err)
	}
	st, err := svc.RunStatus(ctx, mcp.NewRunHandle("L-1"))
	if err != nil || st.State != mcp.StateRunning || st.Attempt != 2 {
		t.Fatalf("RunStatus = %+v, err=%v", st, err)
	}
	out, err := svc.RunOutput(ctx, mcp.NewRunHandle("L-1"))
	if err != nil || out.Tail != "live output line" {
		t.Fatalf("RunOutput = %+v, err=%v", out, err)
	}
	spawned, err := svc.SpawnRun(ctx, mcp.RunSpec{IssueID: "S-1", Prompt: "go"})
	if err != nil || spawned.String() != "S-1" || src.lastSpawn.Prompt != "go" {
		t.Fatalf("SpawnRun = %q, err=%v", spawned, err)
	}
	canceled, err := svc.CancelRun(ctx, mcp.NewRunHandle("S-1"))
	if err != nil || canceled.State != mcp.StateCanceled {
		t.Fatalf("CancelRun = %+v, err=%v", canceled, err)
	}
}

func TestServiceOfflineFallbackAndDaemonRequiredErrors(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	cfg := &config.Config{
		Harness:  "pi",
		Trackers: []config.Tracker{{Name: "local", Type: "repo", Path: repoDir}},
	}

	// Seed an on-disk live projection (no stateapi descriptor).
	livePath := daemon.LivePath(stateDir, cfg)
	if err := os.MkdirAll(filepath.Dir(livePath), 0o700); err != nil {
		t.Fatal(err)
	}
	snap := daemon.LiveSnapshot{
		PID:       os.Getpid(),
		UpdatedAt: time.Now(),
		Runs: []daemon.LiveRun{
			{
				Progress:  symphony.Progress{IssueID: "OFF-1", Title: "offline issue", Phase: "running", Attempt: 1},
				UpdatedAt: time.Now(),
				Tail:      "projection tail",
			},
		},
		History: []daemon.LiveRun{
			{
				Progress:  symphony.Progress{IssueID: "HIST-1", Title: "done issue", Phase: "stopped: gate green", Attempt: 1},
				UpdatedAt: time.Now().Add(-time.Minute),
			},
		},
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(livePath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	svc := New(Options{
		Config:   cfg,
		StateDir: stateDir,
		Machine:  "offline-box",
		Actor:    "lambe@offline-box",
		Version:  "v1.0.0",
	})
	defer svc.Close()
	ctx := t.Context()

	gotCfg, err := svc.Config(ctx)
	if err != nil || gotCfg.Config.Harness != "pi" || gotCfg.Daemon.PID != 0 {
		t.Fatalf("offline Config = %+v, err=%v", gotCfg, err)
	}
	gotHist, err := svc.History(ctx)
	if err != nil || len(gotHist.Runs) != 1 || gotHist.Runs[0].Issue != "HIST-1" {
		t.Fatalf("offline History = %+v, err=%v", gotHist, err)
	}
	gotIssue, err := svc.Issue(ctx, "OFF-1")
	if err != nil || gotIssue.Issue != "OFF-1" || gotIssue.Tail != "projection tail" {
		t.Fatalf("offline Issue = %+v, err=%v", gotIssue, err)
	}
	if _, err := svc.Refresh(ctx); !errors.Is(err, ErrLiveDaemonRequired) {
		t.Fatalf("offline Refresh err = %v, want ErrLiveDaemonRequired", err)
	}
	dryRun := false
	if _, err := svc.Enqueue(ctx, httpstate.EnqueueRequest{Issue: "Q-1", Workflow: "Repo", DryRun: &dryRun}, "idemp-1"); !errors.Is(err, ErrLiveDaemonRequired) {
		t.Fatalf("offline idempotent Enqueue err = %v, want ErrLiveDaemonRequired", err)
	}
	var depthErr *mcp.DepthError
	if _, err := svc.SpawnRun(ctx, mcp.RunSpec{IssueID: "D-1", Depth: 1}); !errors.As(err, &depthErr) {
		t.Fatalf("over-depth SpawnRun err = %v, want *mcp.DepthError", err)
	}
}

func TestServicePrepareFailsFastOfflineAndSucceedsWithLiveDaemon(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	cfg := &config.Config{
		Trackers: []config.Tracker{{Name: "local", Type: "repo", Path: repoDir}},
	}
	// Offline with empty PATH (no bd): Prepare must fail fast.
	t.Setenv("PATH", t.TempDir())
	offline := New(Options{Config: cfg, StateDir: stateDir, Machine: "box", Actor: "lambe@box"})
	defer offline.Close()
	if err := offline.Prepare(t.Context()); err == nil || !strings.Contains(err.Error(), "find bd binary") {
		t.Fatalf("offline Prepare = %v, want missing bd binary error", err)
	}
	// With a live daemon descriptor, Prepare succeeds even without bd on PATH.
	startLiveStub(t, stateDir, cfg, &stubLiveSource{identity: httpstate.Daemon{PID: 42}})
	live := New(Options{Config: cfg, StateDir: stateDir, Machine: "box", Actor: "lambe@box"})
	defer live.Close()
	if err := live.Prepare(t.Context()); err != nil {
		t.Fatalf("live Prepare = %v, want nil", err)
	}
}

// quotaLiveSource adds host quota to the live stub; without it the stub's
// /api/v1/quota answers 503 quota_unavailable.
type quotaLiveSource struct {
	*stubLiveSource
	summary httpstate.QuotaSummary
	lastReq httpstate.QuotaRequest
}

func (s *quotaLiveSource) Quota(_ context.Context, req httpstate.QuotaRequest) (httpstate.QuotaSummary, error) {
	s.lastReq = req
	return s.summary, nil
}

// fakeQuotaCollector answers cswap and ccusage from memory and counts calls.
func fakeQuotaCollector(calls *atomic.Int32) *daemon.HostQuotaCollector {
	return daemon.NewHostQuotaCollector(daemon.HostQuotaOptions{
		CswapBin:       "/fake/cswap",
		CCUsageBin:     "/fake/ccusage",
		SpendHarnesses: []string{"claude"},
		LookPath:       func(bin string) (string, error) { return bin, nil },
		Runner: func(_ context.Context, bin string, _ []string, _ int64) ([]byte, error) {
			calls.Add(1)
			if bin == "/fake/ccusage" {
				return []byte(`{"daily":[{"date":"2026-12-28","costUSD":3.25,"totalTokens":10000}]}`), nil
			}
			return []byte(`{"schemaVersion":1,"activeAccountNumber":1,"accounts":[{"number":1,"alias":"direct","active":true}]}`), nil
		},
	})
}

func TestServiceQuotaProxiesLiveDaemon(t *testing.T) {
	stateDir := t.TempDir()
	cfg := &config.Config{Trackers: []config.Tracker{{Name: "local", Type: "repo", Path: t.TempDir()}}}
	src := &quotaLiveSource{
		stubLiveSource: &stubLiveSource{identity: httpstate.Daemon{PID: 99, Machine: "livebox"}},
		summary: httpstate.QuotaSummary{
			Cswap: httpstate.CswapQuotaDTO{Available: true, Accounts: []httpstate.CswapAccountDTO{{Number: 1, Alias: "live"}}},
			Spend: &httpstate.SpendSummaryDTO{Available: true, TotalCostUSD: 12.5},
		},
	}
	startLiveStub(t, stateDir, cfg, src)
	var calls atomic.Int32
	svc := New(Options{Config: cfg, StateDir: stateDir, QuotaCollector: fakeQuotaCollector(&calls)})
	defer svc.Close()

	got, err := svc.Quota(t.Context(), true)
	if err != nil || got.Daemon.PID != 99 || len(got.Cswap.Accounts) != 1 || got.Cswap.Accounts[0].Alias != "live" {
		t.Fatalf("Quota = %+v, err=%v", got, err)
	}
	if !src.lastReq.IncludeSpend || got.Spend == nil || got.Spend.TotalCostUSD != 12.5 {
		t.Fatalf("spend request = %+v, response = %+v", src.lastReq, got.Spend)
	}
	if calls.Load() != 0 {
		t.Fatalf("a live answer still ran %d host commands", calls.Load())
	}
	if _, err := svc.Quota(t.Context(), false); err != nil || src.lastReq.IncludeSpend {
		t.Fatalf("Quota(false) request = %+v, err=%v", src.lastReq, err)
	}
}

func TestServiceQuotaFallsBackToTheHost(t *testing.T) {
	cfg := &config.Config{Trackers: []config.Tracker{{Name: "local", Type: "repo", Path: t.TempDir()}}}
	clientFor := func(url string) func(context.Context) (*stateapi.Client, error) {
		return func(context.Context) (*stateapi.Client, error) {
			return stateapi.NewClient(
				stateapi.Endpoint{Addr: strings.TrimPrefix(url, "http://"), Token: "ops-test-fixture"},
				stateapi.WithAttempts(1), stateapi.WithCacheTTL(0),
			)
		}
	}
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	unwiredDir := t.TempDir()
	startLiveStub(t, unwiredDir, cfg, &stubLiveSource{identity: httpstate.Daemon{PID: 99}})

	for name, opts := range map[string]Options{
		"no daemon":         {Config: cfg, StateDir: t.TempDir()},
		"no configuration":  {StateDir: t.TempDir()},
		"daemon gone":       {Config: cfg, StateDir: t.TempDir(), ClientFactory: clientFor(stopped.URL)},
		"daemon too old":    {Config: cfg, StateDir: t.TempDir(), ClientFactory: clientFor(notFound.URL)},
		"quota unavailable": {Config: cfg, StateDir: unwiredDir},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			opts.Machine, opts.Version = "offline-box", "v1.0.0"
			opts.QuotaCollector = fakeQuotaCollector(&calls)
			svc := New(opts)
			defer svc.Close()

			got, err := svc.Quota(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			if got.Daemon.PID != 0 || got.Daemon.Machine != "offline-box" || got.SchemaVersion != httpstate.SchemaVersion {
				t.Fatalf("offline header = %+v", got)
			}
			if len(got.Cswap.Accounts) != 1 || got.Cswap.Accounts[0].Alias != "direct" || got.Spend != nil {
				t.Fatalf("offline quota = %+v", got)
			}
			got, err = svc.Quota(t.Context(), true)
			if err != nil || got.Spend == nil || got.Spend.TotalCostUSD != 3.25 {
				t.Fatalf("offline spend = %+v, err=%v", got.Spend, err)
			}
			if !got.Cswap.Cached || calls.Load() != 2 {
				t.Fatalf("cached=%t calls=%d, want one cswap and one ccusage call", got.Cswap.Cached, calls.Load())
			}
		})
	}
}

func TestServiceQuotaReportsCancellation(t *testing.T) {
	var calls atomic.Int32
	svc := New(Options{StateDir: t.TempDir(), QuotaCollector: fakeQuotaCollector(&calls)})
	defer svc.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.Quota(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("Quota = %v, want context.Canceled", err)
	}
}
