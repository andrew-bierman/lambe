package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

type fakeOperations struct {
	state        httpstate.SnapshotResponse
	queue        httpstate.QueueResponse
	history      httpstate.HistoryResponse
	issue        httpstate.IssueResponse
	config       httpstate.ConfigResponse
	claims       httpstate.ClaimsResponse
	releaseResp  httpstate.ClaimReleaseResponse
	lastRelease  httpstate.ClaimReleaseRequest
	refreshResp  httpstate.RefreshResponse
	enqueueResp  httpstate.EnqueueResponse
	lastEnqueue  httpstate.EnqueueRequest
	lastIdempKey string
	instances    InstancesResult
}

func (f *fakeOperations) State(context.Context) (httpstate.SnapshotResponse, error) {
	return f.state, nil
}

func (f *fakeOperations) Queue(context.Context) (httpstate.QueueResponse, error) {
	return f.queue, nil
}

func (f *fakeOperations) History(context.Context) (httpstate.HistoryResponse, error) {
	return f.history, nil
}

func (f *fakeOperations) Issue(_ context.Context, id string) (httpstate.IssueResponse, error) {
	out := f.issue
	out.Issue = id
	return out, nil
}

func (f *fakeOperations) Config(context.Context) (httpstate.ConfigResponse, error) {
	return f.config, nil
}

func (f *fakeOperations) Claims(context.Context) (httpstate.ClaimsResponse, error) {
	return f.claims, nil
}

func (f *fakeOperations) ReleaseClaim(_ context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	f.lastRelease = req
	return f.releaseResp, nil
}

func (f *fakeOperations) Refresh(context.Context) (httpstate.RefreshResponse, error) {
	return f.refreshResp, nil
}

func (f *fakeOperations) Enqueue(_ context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	f.lastEnqueue = req
	f.lastIdempKey = key
	return f.enqueueResp, nil
}

func (f *fakeOperations) Instances(context.Context) (InstancesResult, error) {
	return f.instances, nil
}

func sampleOperations() *fakeOperations {
	d := httpstate.DaemonDTO{PID: 42, Machine: "box", Actor: "lambe@box", Version: "v1.2.3"}
	return &fakeOperations{
		state: httpstate.SnapshotResponse{
			SchemaVersion:  httpstate.SchemaVersion,
			Daemon:         d,
			Runs:           []httpstate.RunDTO{{Issue: "T-1", State: "running", Attempt: 1, LastEventAge: "5s", Phase: "running"}},
			NeedsHuman:     []httpstate.NeedsHumanDTO{},
			GateRejections: []httpstate.GateRejectionDTO{},
		},
		queue: httpstate.QueueResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Rows:          []httpstate.QueueRowDTO{{ID: "Q-1", Title: "ready work"}},
		},
		history: httpstate.HistoryResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Runs:          []httpstate.HistoryRunDTO{{Issue: "H-1", Phase: "stopped: gate green", Attempt: 1, AttemptCount: 1}},
		},
		issue: httpstate.IssueResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			State:         "running",
			Attempt:       2,
			Phase:         "gating",
			LastEventAge:  "10s",
			Tail:          "recent line",
		},
		config: httpstate.ConfigResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Config: httpstate.ConfigSummaryDTO{
				Machine:   "box",
				Harness:   "claude",
				Trackers:  []httpstate.ConfigTrackerDTO{{Name: "local", Type: "repo", Path: "/repo"}},
				Workflows: []httpstate.ConfigWorkflowDTO{{Name: "Review", Label: "lambe:review", Path: "/repo/REVIEW.md"}},
			},
		},
		claims: httpstate.ClaimsResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Claims:        []httpstate.OrphanClaimDTO{{Issue: "O-1", Owner: "lambe@box", Reason: "legacy-blocked"}},
		},
		releaseResp: httpstate.ClaimReleaseResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Issue:         "O-1",
			Released:      true,
			Forced:        true,
		},
		refreshResp: httpstate.RefreshResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        d,
			Accepted:      true,
			Queued:        true,
		},
		enqueueResp: httpstate.EnqueueResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Issue:         "Q-1",
			Workflow:      "Review",
			ReceiptID:     "rcpt-1",
			Applied:       true,
			WouldAddLabel: true,
		},
		instances: InstancesResult{
			StateDir:    "/state",
			Source:      "default",
			Exists:      true,
			LiveDir:     "/state/live",
			Descriptors: []InstanceEntry{{Path: "/state/live/stateapi-a.json", Instance: "lambe-a", Addr: "127.0.0.1:9000", PID: 42, StartedAt: "2026-12-20T00:00:00Z"}},
		},
	}
}

func TestOperationsToolsAdvertisedAndCallable(t *testing.T) {
	ctx := t.Context()
	st, ct := mcp.NewInMemoryTransports()
	fc := newFakeControl()
	ops := sampleOperations()
	srv := New(fc, Options{Env: []string{}, Version: "v1.2.3", Operations: ops})
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("connect server: %v", err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}

	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	wantReadOnly := map[string]bool{
		ToolStatus: true, ToolOutput: true, ToolList: true,
		ToolState: true, ToolQueue: true, ToolHistory: true, ToolIssue: true,
		ToolConfig: true, ToolClaimsList: true, ToolInstances: true,
		ToolSpawn: false, ToolCancel: false, ToolClaimsRelease: false,
		ToolRefresh: false, ToolEnqueue: false,
	}
	if len(list.Tools) != len(wantReadOnly) {
		t.Fatalf("advertised %d tools, want %d", len(list.Tools), len(wantReadOnly))
	}
	for _, tool := range list.Tools {
		wantRO, ok := wantReadOnly[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %s missing InputSchema", tool.Name)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != wantRO {
			t.Errorf("tool %s ReadOnlyHint = %+v, want %v", tool.Name, tool.Annotations, wantRO)
		}
	}

	call := func(name string, args any, into any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("call %s: %v", name, err)
		}
		if into != nil && !res.IsError {
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatalf("marshal %s: %v", name, err)
			}
			if err := json.Unmarshal(raw, into); err != nil {
				t.Fatalf("unmarshal %s: %v", name, err)
			}
		}
		return res
	}

	var snap httpstate.SnapshotResponse
	if res := call(ToolState, struct{}{}, &snap); res.IsError || len(snap.Runs) != 1 || snap.Runs[0].Issue != "T-1" {
		t.Fatalf("lambe_state = %+v (isErr=%v)", snap, res.IsError)
	}
	var queue httpstate.QueueResponse
	if res := call(ToolQueue, struct{}{}, &queue); res.IsError || len(queue.Rows) != 1 || queue.Rows[0].ID != "Q-1" {
		t.Fatalf("lambe_queue = %+v", queue)
	}
	var hist httpstate.HistoryResponse
	if res := call(ToolHistory, struct{}{}, &hist); res.IsError || len(hist.Runs) != 1 || hist.Runs[0].Issue != "H-1" {
		t.Fatalf("lambe_history = %+v", hist)
	}
	var issue httpstate.IssueResponse
	if res := call(ToolIssue, issueArgs{Issue: "T-1"}, &issue); res.IsError || issue.Issue != "T-1" || issue.Phase != "gating" {
		t.Fatalf("lambe_issue = %+v", issue)
	}
	var cfg httpstate.ConfigResponse
	if res := call(ToolConfig, struct{}{}, &cfg); res.IsError || cfg.Config.Harness != "claude" {
		t.Fatalf("lambe_config = %+v", cfg)
	}
	var claims httpstate.ClaimsResponse
	if res := call(ToolClaimsList, struct{}{}, &claims); res.IsError || len(claims.Claims) != 1 || claims.Claims[0].Issue != "O-1" {
		t.Fatalf("lambe_claims_list = %+v", claims)
	}
	var rel httpstate.ClaimReleaseResponse
	if res := call(ToolClaimsRelease, claimsReleaseArgs{Issue: "O-1", Force: true}, &rel); res.IsError || !rel.Released || !ops.lastRelease.Force {
		t.Fatalf("lambe_claims_release = %+v", rel)
	}
	var ref httpstate.RefreshResponse
	if res := call(ToolRefresh, struct{}{}, &ref); res.IsError || !ref.Accepted || !ref.Queued {
		t.Fatalf("lambe_refresh = %+v", ref)
	}
	dryRun := false
	var enq httpstate.EnqueueResponse
	if res := call(ToolEnqueue, enqueueArgs{Issue: "Q-1", Workflow: "Review", DryRun: &dryRun, IdempotencyKey: "k-1"}, &enq); res.IsError || !enq.Applied || ops.lastIdempKey != "k-1" {
		t.Fatalf("lambe_enqueue = %+v (key=%q)", enq, ops.lastIdempKey)
	}
	var inst InstancesResult
	if res := call(ToolInstances, struct{}{}, &inst); res.IsError || len(inst.Descriptors) != 1 || inst.Descriptors[0].Instance != "lambe-a" {
		t.Fatalf("lambe_instances = %+v", inst)
	}

	// Input validation rejects malformed arguments cleanly.
	if res := call(ToolIssue, issueArgs{Issue: "bad id"}, nil); !res.IsError {
		t.Error("lambe_issue accepted whitespace issue id")
	}
	if res := call(ToolClaimsRelease, claimsReleaseArgs{Issue: "-bad"}, nil); !res.IsError {
		t.Error("lambe_claims_release accepted leading dash")
	}
	if res := call(ToolEnqueue, enqueueArgs{Issue: "Q-1", Workflow: ""}, nil); !res.IsError {
		t.Error("lambe_enqueue accepted empty workflow")
	}
}

func TestStreamableHTTPHandlerEndToEnd(t *testing.T) {
	ctx := t.Context()
	fc := newFakeControl()
	ops := sampleOperations()
	srv := New(fc, Options{Env: []string{}, Version: "v1.2.3", Operations: ops})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "http-client", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("streamable connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools over HTTP: %v", err)
	}
	if len(tools.Tools) != 15 {
		t.Fatalf("got %d tools over HTTP, want 15", len(tools.Tools))
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ToolConfig, Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("CallTool(lambe_config) over HTTP: res=%+v err=%v", res, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got httpstate.ConfigResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Config.Harness != "claude" || len(got.Config.Workflows) != 1 {
		t.Fatalf("config over HTTP = %+v", got)
	}
}

func TestOutputPropagatesUpstreamTruncatedFlag(t *testing.T) {
	h := newHarness(t, Options{})
	var out spawnResult
	h.call(ToolSpawn, spawnArgs{IssueID: "iss-t", Prompt: "p"}, &out)
	h.fc.setOutput(t, mustHandle(t, out.Handle), RunOutput{Tail: "short", Truncated: true})

	var resOut outputResult
	res := h.call(ToolOutput, outputArgs{Handle: out.Handle}, &resOut)
	if res.IsError || !resOut.Truncated || resOut.Tail != "short" {
		t.Fatalf("output = %+v, isErr=%v", resOut, res.IsError)
	}
}
