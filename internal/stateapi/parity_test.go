package stateapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

type paritySource struct {
	identity     httpstate.Daemon
	snapshot     httpstate.Snapshot
	queue        httpstate.Queue
	history      httpstate.History
	config       httpstate.ConfigSummaryDTO
	claims       []httpstate.OrphanClaim
	stateCalls   atomic.Int32
	refreshCalls atomic.Int32
	enqueueCalls atomic.Int32
	lastKey      string
	spawnErr     error
	cancelErr    error
	releaseErr   error
}

func (s *paritySource) Snapshot() httpstate.Snapshot {
	s.stateCalls.Add(1)
	return s.snapshot
}

func (s *paritySource) Issue(string) (httpstate.IssueState, bool) {
	return httpstate.IssueState{State: "running", Attempt: 1}, true
}

func (s *paritySource) Queue() httpstate.Queue     { return s.queue }
func (s *paritySource) History() httpstate.History { return s.history }
func (s *paritySource) Identity() httpstate.Daemon { return s.identity }
func (s *paritySource) Refresh() bool              { return s.refreshCalls.Add(1) == 1 }

func (s *paritySource) Config(context.Context) (httpstate.ConfigSummaryDTO, error) {
	return s.config, nil
}

func (s *paritySource) Claims(context.Context) ([]httpstate.OrphanClaim, time.Time, error) {
	return s.claims, time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), nil
}

func (s *paritySource) ReleaseClaim(_ context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	if s.releaseErr != nil {
		return httpstate.ClaimReleaseResponse{}, s.releaseErr
	}
	return httpstate.ClaimReleaseResponse{Issue: req.Issue, Released: true, Forced: req.Force}, nil
}

func (s *paritySource) Enqueue(_ context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	s.enqueueCalls.Add(1)
	s.lastKey = key
	return httpstate.EnqueueResponse{
		Issue:         req.Issue,
		Workflow:      req.Workflow,
		ReceiptID:     "rcpt-" + key,
		Applied:       req.DryRun != nil && !*req.DryRun,
		WouldAddLabel: true,
	}, nil
}

func (s *paritySource) SpawnRun(_ context.Context, req httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error) {
	if s.spawnErr != nil {
		return httpstate.RunSpawnResponse{}, s.spawnErr
	}
	return httpstate.RunSpawnResponse{Handle: req.IssueID, IssueID: req.IssueID, Status: "pending"}, nil
}

func (s *paritySource) CancelRun(_ context.Context, req httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error) {
	if s.cancelErr != nil {
		return httpstate.RunCancelResponse{}, s.cancelErr
	}
	return httpstate.RunCancelResponse{Handle: req.Handle, State: "canceled", Outcome: "canceled by caller"}, nil
}

func TestClientParityMethodsAndCacheInvalidation(t *testing.T) {
	src := &paritySource{
		identity: httpstate.Daemon{PID: 55, Machine: "box", Actor: "lambe@box"},
		config: httpstate.ConfigSummaryDTO{
			Machine:   "box",
			Harness:   "codex",
			Trackers:  []httpstate.ConfigTrackerDTO{{Name: "local", Type: "repo", Path: "/repo"}},
			Workflows: []httpstate.ConfigWorkflowDTO{{Name: "Repo", Label: "lambe:repo", Path: "/repo/WORKFLOW.md"}},
		},
		claims: []httpstate.OrphanClaim{{Issue: "C-1", Owner: "lambe@box", Reason: "legacy-blocked"}},
	}
	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	srv := httpstate.New(src, ln)
	srv.Wrap(httpstate.BearerAuth(token, "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()

	client, err := NewClient(endpointFor(srv.Addr().String()), WithCacheTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// GET Config + Claims round-trip.
	cfg, err := client.Config(ctx)
	if err != nil || cfg.Config.Harness != "codex" || len(cfg.Config.Trackers) != 1 {
		t.Fatalf("Config = %+v, err=%v", cfg, err)
	}
	claims, err := client.Claims(ctx)
	if err != nil || len(claims.Claims) != 1 || claims.Claims[0].Issue != "C-1" {
		t.Fatalf("Claims = %+v, err=%v", claims, err)
	}

	// Populate GET cache, then verify Refresh invalidates it.
	if _, err := client.State(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.State(ctx); err != nil {
		t.Fatal(err)
	}
	if src.stateCalls.Load() != 1 {
		t.Fatalf("expected cached State read, got %d calls", src.stateCalls.Load())
	}
	ref, err := client.Refresh(ctx)
	if err != nil || !ref.Accepted || !ref.Queued {
		t.Fatalf("Refresh = %+v, err=%v", ref, err)
	}
	if _, err := client.State(ctx); err != nil {
		t.Fatal(err)
	}
	if src.stateCalls.Load() != 2 {
		t.Fatalf("Refresh did not invalidate cache; state calls = %d", src.stateCalls.Load())
	}

	// Enqueue apply forwards Idempotency-Key.
	dryRun := false
	enq, err := client.Enqueue(ctx, httpstate.EnqueueRequest{Issue: "T-1", Workflow: "Repo", DryRun: &dryRun}, "idemp-42")
	if err != nil || !enq.Applied || enq.ReceiptID != "rcpt-idemp-42" || src.lastKey != "idemp-42" {
		t.Fatalf("Enqueue = %+v, err=%v (key=%q)", enq, err, src.lastKey)
	}

	// ReleaseClaim, SpawnRun, CancelRun round-trips.
	rel, err := client.ReleaseClaim(ctx, httpstate.ClaimReleaseRequest{Issue: "C-1", Force: true})
	if err != nil || !rel.Released || !rel.Forced {
		t.Fatalf("ReleaseClaim = %+v, err=%v", rel, err)
	}
	sp, err := client.SpawnRun(ctx, httpstate.RunSpawnRequest{IssueID: "R-1", Prompt: "run it"})
	if err != nil || sp.Handle != "R-1" || sp.Status != "pending" {
		t.Fatalf("SpawnRun = %+v, err=%v", sp, err)
	}
	can, err := client.CancelRun(ctx, httpstate.RunCancelRequest{Handle: "R-1"})
	if err != nil || can.State != "canceled" {
		t.Fatalf("CancelRun = %+v, err=%v", can, err)
	}

	// Typed StatusError never leaks bearer token.
	src.spawnErr = httpstate.ErrRunDepthRefused
	_, err = client.SpawnRun(ctx, httpstate.RunSpawnRequest{IssueID: "R-2", CallerDepth: 1})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusForbidden || se.Envelope.Error != "depth_refused" {
		t.Fatalf("depth error = %v, want 403 depth_refused", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("bearer token leaked in error: %v", err)
	}
}

func TestClientPostNeverAutoRetries(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		// Drop connection abruptly to trigger a transport error.
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")
	client, err := NewClient(endpointFor(addr), WithAttempts(3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Refresh(t.Context()); err == nil {
		t.Fatal("expected transport error on dropped connection")
	}
	if hits.Load() != 1 {
		t.Fatalf("POST retried: saw %d attempts, want 1", hits.Load())
	}
}
