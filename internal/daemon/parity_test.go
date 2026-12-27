package daemon

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestDaemonStateAPIPairityAndMountedHTTPMCP(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	cfg := stateAPIConfig(repoDir, true)
	cfg.Harness = "claude"
	cfg.Workflows = []config.NamedWorkflow{
		{Name: "Repo tasks", Label: "lambe:repo", Path: "/repo/WORKFLOW.md"},
	}

	tr := newFakeTracker()
	tr.issues["closed-1"] = tracker.Issue{ID: "closed-1", Title: "already done", Status: tracker.StatusClosed}

	opts := testDaemonOptions(stateDir, cfg, nil)
	opts.Wire = func(a *Assembly) error {
		a.Trackers = []tracker.Tracker{tr}
		return nil
	}
	stop, done := startTestDaemon(t, opts)
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("daemon stop: %v", err)
		}
	})

	desc := waitForDescriptor(t, StateAPIPath(stateDir, cfg), 10*time.Second)
	base := "http://" + desc.Addr

	// 1. Auth & Host guard apply identically to /api/v1/config, /api/v1/claims, and /mcp.
	for _, path := range []string{"/api/v1/config", "/api/v1/claims", "/mcp"} {
		resp, err := stateAPIRequest(t, http.MethodGet, base+path, "", "")
		if err != nil {
			t.Fatalf("%s unauth: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s unauth status = %d, want 401", path, resp.StatusCode)
		}
		badHost, err := stateAPIRequest(t, http.MethodGet, base+path, desc.BearerToken, "evil.example:80")
		if err != nil {
			t.Fatalf("%s bad host: %v", path, err)
		}
		_ = badHost.Body.Close()
		if badHost.StatusCode != http.StatusForbidden {
			t.Errorf("%s bad host status = %d, want 403", path, badHost.StatusCode)
		}
	}

	// 2. GET /api/v1/config returns non-secret summary matching configured harness & workflow.
	cfgResp, err := stateAPIRequest(t, http.MethodGet, base+"/api/v1/config", desc.BearerToken, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfgResp.Body.Close() }()
	if cfgResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/config = %d, want 200", cfgResp.StatusCode)
	}
	var gotCfg httpstate.ConfigResponse
	if err := json.NewDecoder(cfgResp.Body).Decode(&gotCfg); err != nil {
		t.Fatal(err)
	}
	if gotCfg.Config.Harness != "claude" || len(gotCfg.Config.Workflows) != 1 || gotCfg.Config.Workflows[0].Name != "Repo tasks" {
		t.Fatalf("config = %+v", gotCfg)
	}

	// 3. POST /api/v1/runs/spawn enforces depth ceiling (403) and closed issue refusal (422).
	post := func(path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+desc.BearerToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	if r := post("/api/v1/runs/spawn", `{"issue_id":"deep-1","caller_depth":1}`); r.StatusCode != http.StatusForbidden {
		t.Fatalf("over-depth spawn status = %d, want 403", r.StatusCode)
	}
	if r := post("/api/v1/runs/spawn", `{"issue_id":"closed-1","prompt":"rework"}`); r.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("closed-issue spawn status = %d, want 422", r.StatusCode)
	}

	// 4. Authenticated Streamable HTTP MCP client connects to /mcp and exercises unified tools.
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: bearerTransport{token: desc.BearerToken},
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "daemon-e2e-mcp", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &sdkmcp.StreamableClientTransport{
		Endpoint:   base + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	defer func() { _ = cs.Close() }()

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools /mcp: %v", err)
	}
	if len(tools.Tools) != 15 {
		t.Fatalf("/mcp advertised %d tools, want 15", len(tools.Tools))
	}

	callDecode := func(tool string, args map[string]any, into any) {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("CallTool(%s): res=%+v err=%v", tool, res, err)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), desc.BearerToken) {
			t.Fatalf("tool %s leaked bearer token in response", tool)
		}
		if into != nil {
			if err := json.Unmarshal(raw, into); err != nil {
				t.Fatalf("decode %s: %v", tool, err)
			}
		}
	}

	var mcpCfg httpstate.ConfigResponse
	callDecode(mcp.ToolConfig, map[string]any{}, &mcpCfg)
	if mcpCfg.Config.Harness != "claude" || mcpCfg.Daemon.PID != desc.PID {
		t.Fatalf("mcp lambe_config = %+v", mcpCfg)
	}

	var spawned struct {
		Handle  string `json:"handle"`
		IssueID string `json:"issue_id"`
		Status  string `json:"status"`
	}
	callDecode(mcp.ToolSpawn, map[string]any{"issue_id": "mcp-1", "prompt": "do work"}, &spawned)
	if spawned.Handle != "mcp-1" || spawned.Status != "pending" {
		t.Fatalf("mcp lambe_spawn = %+v", spawned)
	}

	var issueDetail httpstate.IssueResponse
	callDecode(mcp.ToolIssue, map[string]any{"issue": "mcp-1"}, &issueDetail)
	if issueDetail.Issue != "mcp-1" || issueDetail.State != "pending" {
		t.Fatalf("mcp lambe_issue = %+v", issueDetail)
	}

	var snap httpstate.SnapshotResponse
	callDecode(mcp.ToolState, map[string]any{}, &snap)
	if len(snap.Runs) != 1 || snap.Runs[0].Issue != "mcp-1" {
		t.Fatalf("mcp lambe_state runs = %+v", snap.Runs)
	}

	var ref httpstate.RefreshResponse
	callDecode(mcp.ToolRefresh, map[string]any{}, &ref)
	if !ref.Accepted {
		t.Fatalf("mcp lambe_refresh = %+v", ref)
	}

	var inst mcp.InstancesResult
	callDecode(mcp.ToolInstances, map[string]any{}, &inst)
	if len(inst.Descriptors) != 1 || inst.Descriptors[0].Instance != desc.Instance {
		t.Fatalf("mcp lambe_instances = %+v", inst)
	}
}
