package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// Parity operator tool names exposed alongside the five core run-control tools.
const (
	ToolState         = "lambe_state"
	ToolQueue         = "lambe_queue"
	ToolHistory       = "lambe_history"
	ToolIssue         = "lambe_issue"
	ToolConfig        = "lambe_config"
	ToolClaimsList    = "lambe_claims_list"
	ToolClaimsRelease = "lambe_claims_release"
	ToolRefresh       = "lambe_refresh"
	ToolEnqueue       = "lambe_enqueue"
	ToolInstances     = "lambe_instances"
)

// InstanceEntry describes one discovered live daemon descriptor without
// credentials, matching stateapi.Entry and `lambe state-dir --json`.
type InstanceEntry struct {
	// Path is the descriptor file path on disk.
	Path string `json:"path"`
	// Instance is the daemon instance name.
	Instance string `json:"instance"`
	// Addr is the validated literal-127.0.0.1 host:port.
	Addr string `json:"addr"`
	// PID is the daemon's process id.
	PID int `json:"pid"`
	// Version is the daemon build version.
	Version string `json:"version,omitempty"`
	// ConfigPath is the configuration file the daemon loaded.
	ConfigPath string `json:"config_path,omitempty"`
	// StartedAt is when the daemon started, RFC 3339 UTC.
	StartedAt string `json:"started_at"`
}

// InstancesResult is the structured reply of lambe_instances, matching
// `lambe state-dir --json` without ever exposing bearer tokens.
type InstancesResult struct {
	// StateDir is the resolved state directory.
	StateDir string `json:"state_dir"`
	// Source is "env" when LAMBE_STATE_DIR chose it, else "default".
	Source string `json:"source"`
	// Exists reports whether StateDir exists on disk.
	Exists bool `json:"exists"`
	// LiveDir is where daemons publish descriptors under StateDir.
	LiveDir string `json:"live_dir"`
	// Descriptors lists live validated descriptors; empty ([]), never null.
	Descriptors []InstanceEntry `json:"descriptors"`
}

// Operations is the full operator parity seam exposed alongside [Control].
// Implementations return the canonical httpstate wire DTOs so MCP tools, HTTP
// API routes, and CLI --json outputs share one structured schema.
type Operations interface {
	// State returns the full supervised snapshot.
	State(ctx context.Context) (httpstate.SnapshotResponse, error)
	// Queue returns ready and blocked tasks for the configured lanes.
	Queue(ctx context.Context) (httpstate.QueueResponse, error)
	// History returns finished and restart-archived attempts grouped per issue.
	History(ctx context.Context) (httpstate.HistoryResponse, error)
	// Issue returns rich detail for one issue identifier.
	Issue(ctx context.Context, id string) (httpstate.IssueResponse, error)
	// Config returns the non-secret runtime configuration summary.
	Config(ctx context.Context) (httpstate.ConfigResponse, error)
	// Claims lists orphaned claims recorded on disk that remain claimed.
	Claims(ctx context.Context) (httpstate.ClaimsResponse, error)
	// ReleaseClaim explicitly releases one orphaned claim.
	ReleaseClaim(ctx context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error)
	// Refresh triggers one immediate background supervision cycle.
	Refresh(ctx context.Context) (httpstate.RefreshResponse, error)
	// Enqueue previews (dry_run true/omitted) or applies a workflow label.
	Enqueue(ctx context.Context, req httpstate.EnqueueRequest, idempotencyKey string) (httpstate.EnqueueResponse, error)
	// Instances enumerates live daemon descriptors without bearer tokens.
	Instances(ctx context.Context) (InstancesResult, error)
}

type issueArgs struct {
	Issue string `json:"issue" jsonschema:"the issue identifier or display identifier to inspect"`
}

type claimsReleaseArgs struct {
	Issue string `json:"issue" jsonschema:"the orphaned issue identifier whose claim should be released"`
	Force bool   `json:"force,omitempty" jsonschema:"when true, bypass orphan-record, workspace, and agent safety checks"`
}

type enqueueArgs struct {
	Issue          string `json:"issue" jsonschema:"the open, unassigned, unblocked issue identifier to route"`
	Workflow       string `json:"workflow" jsonschema:"configured named workflow to assign the issue to"`
	DryRun         *bool  `json:"dry_run,omitempty" jsonschema:"preview without writing when true or omitted; set false to apply the workflow label"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional caller-chosen idempotency key for replay-safe apply"`
}

func (s *Server) registerOperationTools() {
	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolState,
		Description: "Get the full supervised daemon snapshot (matching GET /api/v1/state): active runs with phases and stall verdicts, deferred/wake times, needs-human items, recent gate rejections, heartbeat timestamp, usage totals, and rate limits.",
		Annotations: readOnlyAnnotations("Get supervised state snapshot"),
	}, s.opState)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolQueue,
		Description: "Get the dispatch readiness queue (matching GET /api/v1/queue): ready tasks first, followed by blocked tasks with their reasons and blocking issue IDs.",
		Annotations: readOnlyAnnotations("Get dispatch readiness queue"),
	}, s.opQueue)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolHistory,
		Description: "Get finished and restart-archived run history grouped per issue, newest first, bounded at 100 entries (matching GET /api/v1/history).",
		Annotations: readOnlyAnnotations("Get run history"),
	}, s.opHistory)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolIssue,
		Description: "Get rich detail for one supervised issue (matching GET /api/v1/{issue}): state, operator phase, attempt, turn, session/thread, workspace, workflow, wake_at, last gate preview, bounded 4KB output tail, and stall verdict.",
		Annotations: readOnlyAnnotations("Get issue run detail"),
	}, s.opIssue)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolConfig,
		Description: "Get the non-secret runtime configuration summary (matching GET /api/v1/config): machine, actor, harness, workflow path, dispatch labels, trackers/stores, named workflows, and configured remote hosts.",
		Annotations: readOnlyAnnotations("Get configuration summary"),
	}, s.opConfig)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolClaimsList,
		Description: "List orphaned tracker claims whose continuation state is missing (matching GET /api/v1/claims and `lambe claims list --json`).",
		Annotations: readOnlyAnnotations("List orphaned claims"),
	}, s.opClaimsList)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolClaimsRelease,
		Description: "Release one orphaned claim back to the open pool (matching POST /api/v1/claims/release and `lambe claims release`). Unless force is true, refuses when the issue is not a recorded orphan, still has a workspace, or its agent is not provably gone.",
		Annotations: mutateAnnotations("Release orphaned claim", true, false),
	}, s.opClaimsRelease)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolRefresh,
		Description: "Request one immediate background supervision cycle on the running daemon (matching POST /api/v1/refresh): hub pull, supervisor tick, flush writes, hub push, and projection refresh. Mutating operator action; overlapping requests coalesce.",
		Annotations: mutateAnnotations("Trigger supervision refresh", false, true),
	}, s.opRefresh)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolEnqueue,
		Description: "Preview (default dry_run=true) or apply (dry_run=false) assignment of an open, unassigned, unblocked issue to a configured named workflow (matching POST /api/v1/enqueue and `lambe enqueue`).",
		Annotations: mutateAnnotations("Enqueue issue to workflow", false, true),
	}, s.opEnqueue)

	mcp.AddTool(s.sdk, &mcp.Tool{
		Name:        ToolInstances,
		Description: "Discover live Lambe daemon instances under the state directory (matching `lambe state-dir --json`). Never returns bearer tokens.",
		Annotations: readOnlyAnnotations("List live daemon instances"),
	}, s.opInstances)
}

func (s *Server) opState(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.SnapshotResponse, error) {
	out, err := s.ops.State(ctx)
	return nil, out, err
}

func (s *Server) opQueue(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.QueueResponse, error) {
	out, err := s.ops.Queue(ctx)
	return nil, out, err
}

func (s *Server) opHistory(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.HistoryResponse, error) {
	out, err := s.ops.History(ctx)
	return nil, out, err
}

func (s *Server) opIssue(ctx context.Context, _ *mcp.CallToolRequest, args issueArgs) (*mcp.CallToolResult, httpstate.IssueResponse, error) {
	if strings.TrimSpace(args.Issue) == "" {
		return nil, httpstate.IssueResponse{}, fmt.Errorf("issue is required")
	}
	if _, err := ParseRunHandle(args.Issue); err != nil {
		return nil, httpstate.IssueResponse{}, fmt.Errorf("invalid issue %q: %w", args.Issue, err)
	}
	out, err := s.ops.Issue(ctx, args.Issue)
	return nil, out, err
}

func (s *Server) opConfig(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.ConfigResponse, error) {
	out, err := s.ops.Config(ctx)
	return nil, out, err
}

func (s *Server) opClaimsList(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.ClaimsResponse, error) {
	out, err := s.ops.Claims(ctx)
	return nil, out, err
}

func (s *Server) opClaimsRelease(ctx context.Context, _ *mcp.CallToolRequest, args claimsReleaseArgs) (*mcp.CallToolResult, httpstate.ClaimReleaseResponse, error) {
	if strings.TrimSpace(args.Issue) == "" || strings.HasPrefix(args.Issue, "-") {
		return nil, httpstate.ClaimReleaseResponse{}, fmt.Errorf("valid issue identifier is required")
	}
	if _, err := ParseRunHandle(args.Issue); err != nil {
		return nil, httpstate.ClaimReleaseResponse{}, fmt.Errorf("invalid issue %q: %w", args.Issue, err)
	}
	out, err := s.ops.ReleaseClaim(ctx, httpstate.ClaimReleaseRequest{Issue: args.Issue, Force: args.Force})
	return nil, out, err
}

func (s *Server) opRefresh(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, httpstate.RefreshResponse, error) {
	out, err := s.ops.Refresh(ctx)
	return nil, out, err
}

func (s *Server) opEnqueue(ctx context.Context, _ *mcp.CallToolRequest, args enqueueArgs) (*mcp.CallToolResult, httpstate.EnqueueResponse, error) {
	if strings.TrimSpace(args.Issue) == "" || strings.HasPrefix(args.Issue, "-") {
		return nil, httpstate.EnqueueResponse{}, fmt.Errorf("valid issue identifier is required")
	}
	if strings.TrimSpace(args.Workflow) == "" {
		return nil, httpstate.EnqueueResponse{}, fmt.Errorf("workflow is required")
	}
	out, err := s.ops.Enqueue(ctx, httpstate.EnqueueRequest{
		Issue:    args.Issue,
		Workflow: args.Workflow,
		DryRun:   args.DryRun,
	}, args.IdempotencyKey)
	return nil, out, err
}

func (s *Server) opInstances(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, InstancesResult, error) {
	out, err := s.ops.Instances(ctx)
	if err != nil {
		return nil, InstancesResult{}, err
	}
	if out.Descriptors == nil {
		out.Descriptors = []InstanceEntry{}
	}
	return nil, out, nil
}
