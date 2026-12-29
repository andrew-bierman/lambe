// Package ops provides the shared operator service behind lambe's CLI
// commands and stdio MCP server. Every operation speaks the canonical
// internal/httpstate wire DTOs, prefers a live daemon's local HTTP state API
// when one is running for the configured store, and falls back transparently to
// local tracker and live-projection reads when no daemon state API is active.
package ops

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/enqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

// ErrLiveDaemonRequired reports an operation (such as triggering a daemon
// supervision cycle or recording an idempotent daemon receipt) that requires
// a running daemon with stateapi.enable set.
var ErrLiveDaemonRequired = errors.New("live daemon state API required")

// quotaClientTimeout bounds one live quota read. A daemon with a cold cache
// runs cswap and then ccusage before it answers, which can take longer than
// stateapi.DefaultTimeout.
const quotaClientTimeout = 15 * time.Second

// Options configures a unified operator [Service].
type Options struct {
	// Config is the narrowed configuration for one store (required for
	// store-scoped operations).
	Config *config.Config
	// ConfigPath is the configuration file path reported in daemon metadata.
	ConfigPath string
	// StateDir overrides the resolved state directory; empty uses
	// daemon.ResolveStateDir.
	StateDir string
	// StateDirSource names how StateDir was selected ("env" or "default").
	StateDirSource daemon.StateDirSource
	// Machine is this host's dispatch identity.
	Machine string
	// Actor is the tracker claim identity.
	Actor string
	// Version is the CLI/daemon build version string.
	Version string
	// MaxDepth bounds recursive agent spawns; zero uses mcp.DefaultMaxDepth.
	MaxDepth int
	// Log receives diagnostic messages; nil uses slog.Default.
	Log *slog.Logger
	// LocalControl, when non-nil, supplies the fallback mcp.Control used when
	// no live daemon state API is reachable.
	LocalControl mcp.Control
	// ClientFactory, when non-nil, overrides live stateapi client resolution
	// (tests). Returning stateapi.ErrNotFound triggers offline fallback.
	ClientFactory func(context.Context) (*stateapi.Client, error)
	// QuotaCollector reads host quota when no live daemon can; nil uses the
	// default cached collector.
	QuotaCollector *daemon.HostQuotaCollector
}

// EnqueueOutcome pairs the wire DTO with the resolved local plan for human CLI
// rendering.
type EnqueueOutcome struct {
	// Response is the canonical wire DTO shared across CLI --json, HTTP, and MCP.
	Response httpstate.EnqueueResponse
	// Plan is the validated enqueue plan when computed locally.
	Plan enqueue.Plan
	// Run is the resolved workflow settings and gates when computed locally.
	Run daemon.RunPlan
	// ViaDaemon reports that the operation was executed by a live daemon.
	ViaDaemon bool
}

// Service implements both [mcp.Control] and [mcp.Operations] over a live
// daemon's state API with transparent offline fallback. It is safe for
// concurrent use.
type Service struct {
	opts     Options
	instance string

	mu           sync.Mutex
	localControl mcp.Control
	releaseLocal func()
}

// Compile-time interface checks.
var (
	_ mcp.Control    = (*Service)(nil)
	_ mcp.Operations = (*Service)(nil)
)

// New builds a Service from opts.
func New(opts Options) *Service {
	if opts.StateDir == "" {
		opts.StateDir, opts.StateDirSource = daemon.ResolveStateDir()
	}
	if opts.StateDirSource == "" {
		opts.StateDirSource = daemon.StateDirDefault
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.QuotaCollector == nil {
		opts.QuotaCollector = daemon.NewHostQuotaCollector(daemon.HostQuotaOptions{})
	}
	var instance string
	if opts.Config != nil {
		instance = strings.TrimSuffix(daemon.InstanceLockName(opts.Config), ".lock")
		if opts.Machine == "" || opts.Actor == "" {
			machine, actor := opts.Config.Identity(os.Hostname)
			opts.Machine = cmp.Or(opts.Machine, machine)
			opts.Actor = cmp.Or(opts.Actor, actor)
		}
	}
	return &Service{
		opts:         opts,
		instance:     instance,
		localControl: opts.LocalControl,
	}
}

// Close releases any lazily opened fallback resources.
func (s *Service) Close() {
	s.mu.Lock()
	release := s.releaseLocal
	s.releaseLocal = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// Prepare verifies that the service has a usable backend before serving: if a
// live daemon state API is reachable for this instance it succeeds immediately,
// otherwise it eagerly opens the local control stack so missing tracker tools
// (such as bd on PATH) fail fast at startup instead of on the first tool call.
func (s *Service) Prepare(ctx context.Context) error {
	if _, ok, err := s.liveClient(ctx); err != nil {
		return err
	} else if ok {
		return nil
	}
	_, err := s.ensureLocalControl(ctx)
	return err
}

// State returns the full supervised snapshot, preferring a live daemon when
// one is serving and falling back to an offline tracker snapshot.
func (s *Service) State(ctx context.Context) (httpstate.SnapshotResponse, error) {
	return s.StateWithMode(ctx, true)
}

// StateWithMode returns the supervised snapshot. When preferLive is true it
// queries a running daemon first; when false it reads the local tracker
// directly without contacting any daemon (preserving offline `lambe status`).
func (s *Service) StateWithMode(ctx context.Context, preferLive bool) (httpstate.SnapshotResponse, error) {
	if preferLive {
		if client, ok, err := s.liveClient(ctx); err != nil {
			return httpstate.SnapshotResponse{}, err
		} else if ok {
			resp, err := client.State(ctx)
			if err == nil {
				return resp, nil
			}
			if !isTransportUnavailable(err) {
				return httpstate.SnapshotResponse{}, formatAPIError(err)
			}
		}
	}
	if s.opts.Config == nil {
		return httpstate.SnapshotResponse{}, errors.New("configuration is required")
	}
	return daemon.BuildStatusSnapshot(ctx, s.opts.Config, s.offlineDaemon(), time.Now())
}

// Queue returns dispatch readiness rows, preferring a live daemon's cached
// projection and falling back to a direct tracker read.
func (s *Service) Queue(ctx context.Context) (httpstate.QueueResponse, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.QueueResponse{}, err
	} else if ok {
		resp, err := client.Queue(ctx)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.QueueResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil {
		return httpstate.QueueResponse{}, errors.New("configuration is required")
	}
	q, err := daemon.ReadQueue(ctx, s.opts.Config, s.opts.Actor)
	if err != nil {
		return httpstate.QueueResponse{}, err
	}
	return httpstate.NewQueueResponse(q, s.offlineDaemon()), nil
}

// History returns grouped terminal and archived run history, preferring a live
// daemon and falling back to the on-disk live projection file.
func (s *Service) History(ctx context.Context) (httpstate.HistoryResponse, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.HistoryResponse{}, err
	} else if ok {
		resp, err := client.History(ctx)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.HistoryResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil {
		return httpstate.HistoryResponse{}, errors.New("configuration is required")
	}
	h := daemon.ReadHistory(s.opts.StateDir, s.opts.Config, time.Now())
	return httpstate.NewHistoryResponse(h, s.offlineDaemon()), nil
}

// Issue returns rich per-issue detail, preferring a live daemon and falling
// back to the live projection and tracker report when offline.
func (s *Service) Issue(ctx context.Context, id string) (httpstate.IssueResponse, error) {
	if id == "" {
		return httpstate.IssueResponse{}, errors.New("issue identifier is required")
	}
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.IssueResponse{}, err
	} else if ok {
		resp, err := client.Issue(ctx, id)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.IssueResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil {
		return httpstate.IssueResponse{}, errors.New("configuration is required")
	}
	st, ok, err := daemon.ReadIssueState(ctx, s.opts.Config, s.opts.StateDir, s.opts.Machine, s.opts.Actor, id)
	if err != nil {
		return httpstate.IssueResponse{}, err
	}
	if !ok {
		return httpstate.IssueResponse{}, fmt.Errorf("unknown issue %q", id)
	}
	return httpstate.NewIssueResponse(id, st, s.offlineDaemon(), time.Now()), nil
}

// Config returns the non-secret runtime configuration summary, preferring a
// live daemon and falling back to the loaded local configuration.
func (s *Service) Config(ctx context.Context) (httpstate.ConfigResponse, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.ConfigResponse{}, err
	} else if ok {
		resp, err := client.Config(ctx)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.ConfigResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil {
		return httpstate.ConfigResponse{}, errors.New("configuration is required")
	}
	return httpstate.NewConfigResponse(
		daemon.ConfigSummary(s.opts.Config, s.opts.Machine, s.opts.Actor),
		s.offlineDaemon(),
	), nil
}

// Quota returns this host's cswap account headroom and, with includeSpend, its
// offline ccusage spend. It prefers a live daemon, which shares one cached read
// between clients. Quota describes the host and not a store, so any failed live
// read falls back to asking the host directly, and no configuration is needed.
func (s *Service) Quota(ctx context.Context, includeSpend bool) (httpstate.QuotaResponse, error) {
	client, ok, err := s.liveClient(ctx, stateapi.WithTimeout(quotaClientTimeout))
	if ok {
		var resp httpstate.QuotaResponse
		if resp, err = client.Quota(ctx, includeSpend); err == nil {
			return resp, nil
		}
	}
	if err != nil {
		// Includes a daemon older than the route, which answers 404.
		s.opts.Log.Debug("live quota read failed; reading the host directly", "error", err.Error())
	}
	q, err := s.opts.QuotaCollector.Read(ctx, httpstate.QuotaRequest{IncludeSpend: includeSpend})
	if err != nil {
		return httpstate.QuotaResponse{}, err
	}
	return httpstate.NewQuotaResponse(q, s.offlineDaemon()), nil
}

// Claims lists orphaned claims recorded on disk that remain claimed in the
// tracker, preferring a live daemon and falling back to direct local reads.
func (s *Service) Claims(ctx context.Context) (httpstate.ClaimsResponse, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.ClaimsResponse{}, err
	} else if ok {
		resp, err := client.Claims(ctx)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.ClaimsResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil || len(s.opts.Config.Trackers) == 0 {
		return httpstate.ClaimsResponse{}, errors.New("no trackers configured")
	}
	local, err := daemon.OpenTracker(s.opts.Config.Trackers[0], "", s.opts.Actor)
	if err != nil {
		return httpstate.ClaimsResponse{}, fmt.Errorf("open tracker %s: %w", s.opts.Config.Trackers[0].Name, err)
	}
	claims, err := daemon.ListOrphanClaims(ctx, local, s.opts.StateDir, s.opts.Config)
	if err != nil {
		return httpstate.ClaimsResponse{}, err
	}
	now := time.Now()
	return httpstate.NewClaimsResponse(daemon.OrphanClaimsToHTTP(claims), now, s.offlineDaemon(), now), nil
}

// ReleaseClaim explicitly releases one orphaned claim back to the open pool,
// preferring a live daemon and falling back to direct tracker release.
func (s *Service) ReleaseClaim(ctx context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	if req.Issue == "" || strings.HasPrefix(req.Issue, "-") {
		return httpstate.ClaimReleaseResponse{}, fmt.Errorf("invalid issue identifier %q", req.Issue)
	}
	if client, ok, err := s.liveClient(ctx); err != nil {
		return httpstate.ClaimReleaseResponse{}, err
	} else if ok {
		resp, err := client.ReleaseClaim(ctx, req)
		if err == nil {
			return resp, nil
		}
		if !isTransportUnavailable(err) {
			return httpstate.ClaimReleaseResponse{}, formatAPIError(err)
		}
	}
	if s.opts.Config == nil || len(s.opts.Config.Trackers) == 0 {
		return httpstate.ClaimReleaseResponse{}, errors.New("no trackers configured")
	}
	local, err := daemon.OpenTracker(s.opts.Config.Trackers[0], "", s.opts.Actor)
	if err != nil {
		return httpstate.ClaimReleaseResponse{}, fmt.Errorf("open tracker %s: %w", s.opts.Config.Trackers[0].Name, err)
	}
	if err := daemon.ReleaseOrphanClaim(ctx, local, s.opts.StateDir, s.opts.Config, req.Issue, req.Force); err != nil {
		return httpstate.ClaimReleaseResponse{}, err
	}
	return httpstate.ClaimReleaseResponse{
		SchemaVersion: httpstate.SchemaVersion,
		Daemon:        httpstate.DaemonDTO(s.offlineDaemon()),
		Issue:         req.Issue,
		Released:      true,
		Forced:        req.Force,
	}, nil
}

// Refresh triggers one immediate background supervision cycle on the running
// daemon's state API.
func (s *Service) Refresh(ctx context.Context) (httpstate.RefreshResponse, error) {
	client, ok, err := s.liveClient(ctx)
	if err != nil {
		return httpstate.RefreshResponse{}, err
	}
	if !ok {
		return httpstate.RefreshResponse{}, fmt.Errorf("%w: no live daemon with stateapi enabled found for instance %q under %s (set stateapi.enable: true and start lambe run)", ErrLiveDaemonRequired, s.instance, s.opts.StateDir)
	}
	resp, err := client.Refresh(ctx)
	if err != nil {
		return httpstate.RefreshResponse{}, formatAPIError(err)
	}
	return resp, nil
}

// Enqueue previews (dry_run true/nil) or applies a workflow label assignment.
// When idempotencyKey is non-empty, the request must be served by a live
// daemon so the receipt is durably recorded; otherwise a live daemon is used
// when available and local tracker routing is used offline.
func (s *Service) Enqueue(ctx context.Context, req httpstate.EnqueueRequest, idempotencyKey string) (httpstate.EnqueueResponse, error) {
	outcome, err := s.EnqueueDetailed(ctx, req, idempotencyKey, idempotencyKey != "")
	if err != nil {
		return httpstate.EnqueueResponse{}, err
	}
	return outcome.Response, nil
}

// EnqueueDetailed executes enqueue and also returns the local plan details
// when evaluated locally, allowing CLI text output and JSON/MCP surfaces to
// share one validation and execution path.
func (s *Service) EnqueueDetailed(ctx context.Context, req httpstate.EnqueueRequest, idempotencyKey string, requireDaemon bool) (EnqueueOutcome, error) {
	apply := req.DryRun != nil && !*req.DryRun
	if idempotencyKey != "" {
		requireDaemon = true
	}
	client, ok, err := s.liveClient(ctx)
	if err != nil {
		return EnqueueOutcome{}, err
	}
	if requireDaemon && !ok {
		return EnqueueOutcome{}, fmt.Errorf("%w: no live daemon with stateapi enabled found for instance %q under %s", ErrLiveDaemonRequired, s.instance, s.opts.StateDir)
	}
	if ok {
		key := idempotencyKey
		if apply && key == "" {
			key, err = randomKey("ops-")
			if err != nil {
				return EnqueueOutcome{}, err
			}
		}
		resp, callErr := client.Enqueue(ctx, req, key)
		if callErr == nil {
			return EnqueueOutcome{Response: resp, ViaDaemon: true}, nil
		}
		if requireDaemon || !isTransportUnavailable(callErr) {
			return EnqueueOutcome{}, formatAPIError(callErr)
		}
	}
	return s.enqueueLocal(ctx, req.Issue, req.Workflow, apply)
}

// EnqueueLocal evaluates (and optionally applies) workflow routing directly
// against the configured primary tracker without contacting a daemon.
func (s *Service) EnqueueLocal(ctx context.Context, id, workflow string, apply bool) (EnqueueOutcome, error) {
	return s.enqueueLocal(ctx, id, workflow, apply)
}

func (s *Service) enqueueLocal(ctx context.Context, id, workflow string, apply bool) (EnqueueOutcome, error) {
	if s.opts.Config == nil || len(s.opts.Config.Trackers) == 0 {
		return EnqueueOutcome{}, errors.New("no trackers configured")
	}
	local, err := daemon.OpenTracker(s.opts.Config.Trackers[0], "", s.opts.Actor)
	if err != nil {
		return EnqueueOutcome{}, err
	}
	set, err := daemon.LoadOverrides(s.opts.Config)
	if err != nil {
		return EnqueueOutcome{}, fmt.Errorf("%w: %w", enqueue.ErrInvalid, err)
	}
	run, err := daemon.PlanWorkflow(s.opts.Config, set.Layers(), workflow)
	if err != nil {
		return EnqueueOutcome{}, err
	}
	plan, err := enqueue.Prepare(ctx, s.opts.Config, local, id, workflow, run.Gates)
	if err != nil {
		return EnqueueOutcome{}, err
	}
	if apply && plan.WouldAdd {
		if err := local.AddWorkflowLabel(ctx, id, plan.Workflow.Label); err != nil {
			return EnqueueOutcome{}, err
		}
		if err := enqueue.Confirm(ctx, s.opts.Config, local, plan); err != nil {
			return EnqueueOutcome{}, err
		}
	}
	return EnqueueOutcome{
		Response: httpstate.EnqueueResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Issue:         id,
			Workflow:      plan.Workflow.Name,
			Applied:       apply,
			WouldAddLabel: plan.WouldAdd,
		},
		Plan: plan,
		Run:  run,
	}, nil
}

// Instances enumerates live validated daemon descriptors under StateDir
// without ever exposing bearer tokens.
func (s *Service) Instances(_ context.Context) (mcp.InstancesResult, error) {
	entries, err := stateapi.List(s.opts.StateDir)
	if err != nil {
		return mcp.InstancesResult{}, err
	}
	_, statErr := os.Stat(s.opts.StateDir)
	out := make([]mcp.InstanceEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, mcp.InstanceEntry(e))
	}
	return mcp.InstancesResult{
		StateDir:    s.opts.StateDir,
		Source:      string(s.opts.StateDirSource),
		Exists:      statErr == nil,
		LiveDir:     stateapi.LiveDir(s.opts.StateDir),
		Descriptors: out,
	}, nil
}

// SpawnRun implements [mcp.Control]. It enforces the supervision depth ceiling,
// proxies to a running daemon's state API when available, and falls back to
// the local control stack offline.
func (s *Service) SpawnRun(ctx context.Context, spec mcp.RunSpec) (mcp.RunHandle, error) {
	maxDepth := s.opts.MaxDepth
	if maxDepth < 1 {
		maxDepth = mcp.DefaultMaxDepth
	}
	if spec.Depth+1 > maxDepth {
		return mcp.RunHandle{}, &mcp.DepthError{CallerDepth: spec.Depth, MaxDepth: maxDepth}
	}
	if client, ok, err := s.liveClient(ctx); err != nil {
		return mcp.RunHandle{}, err
	} else if ok {
		resp, err := client.SpawnRun(ctx, httpstate.RunSpawnRequest{
			IssueID:     spec.IssueID,
			Prompt:      spec.Prompt,
			Workspace:   spec.Workspace,
			CallerDepth: spec.Depth,
		})
		if err == nil {
			return mcp.ParseRunHandle(resp.Handle)
		}
		if !isTransportUnavailable(err) {
			return mcp.RunHandle{}, formatAPIError(err)
		}
	}
	ctl, err := s.ensureLocalControl(ctx)
	if err != nil {
		return mcp.RunHandle{}, err
	}
	return ctl.SpawnRun(ctx, spec)
}

// RunStatus implements [mcp.Control]. When a live daemon is reachable, it reads
// live status from GET /api/v1/{handle}; otherwise it checks local control and
// the on-disk live projection.
func (s *Service) RunStatus(ctx context.Context, handle mcp.RunHandle) (mcp.RunStatus, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return mcp.RunStatus{}, err
	} else if ok {
		resp, err := client.Issue(ctx, handle.String())
		if err == nil {
			return runStatusFromIssue(resp), nil
		}
		if !isTransportUnavailable(err) {
			return mcp.RunStatus{}, formatAPIError(err)
		}
	}
	ctl, err := s.ensureLocalControl(ctx)
	if err != nil {
		return mcp.RunStatus{}, err
	}
	st, err := ctl.RunStatus(ctx, handle)
	if err == nil {
		return st, nil
	}
	if s.opts.Config != nil {
		if proj, found, rerr := daemon.ReadIssueState(ctx, s.opts.Config, s.opts.StateDir, s.opts.Machine, s.opts.Actor, handle.String()); rerr == nil && found {
			return runStatusFromIssue(httpstate.NewIssueResponse(handle.String(), proj, s.offlineDaemon(), time.Now())), nil
		}
	}
	return mcp.RunStatus{}, err
}

// RunOutput implements [mcp.Control]. When a live daemon is reachable, it reads
// the bounded output tail from GET /api/v1/{handle}; otherwise it checks local
// control and the on-disk live projection.
func (s *Service) RunOutput(ctx context.Context, handle mcp.RunHandle) (mcp.RunOutput, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return mcp.RunOutput{}, err
	} else if ok {
		resp, err := client.Issue(ctx, handle.String())
		if err == nil {
			return mcp.RunOutput{Tail: resp.Tail, Truncated: resp.TailTruncated}, nil
		}
		if !isTransportUnavailable(err) {
			return mcp.RunOutput{}, formatAPIError(err)
		}
	}
	ctl, err := s.ensureLocalControl(ctx)
	if err != nil {
		return mcp.RunOutput{}, err
	}
	out, err := ctl.RunOutput(ctx, handle)
	if err == nil {
		return out, nil
	}
	if s.opts.Config != nil {
		if proj, found, rerr := daemon.ReadIssueState(ctx, s.opts.Config, s.opts.StateDir, s.opts.Machine, s.opts.Actor, handle.String()); rerr == nil && found {
			return mcp.RunOutput{Tail: proj.Tail}, nil
		}
	}
	return mcp.RunOutput{}, err
}

// CancelRun implements [mcp.Control]. When a live daemon is reachable, it sends
// POST /api/v1/runs/cancel so the running daemon terminates the live process
// group; otherwise it delegates to local control.
func (s *Service) CancelRun(ctx context.Context, handle mcp.RunHandle) (mcp.CancelResult, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return mcp.CancelResult{}, err
	} else if ok {
		resp, err := client.CancelRun(ctx, httpstate.RunCancelRequest{Handle: handle.String()})
		if err == nil {
			return mcp.CancelResult{State: parseRunState(resp.State), Outcome: resp.Outcome}, nil
		}
		if !isTransportUnavailable(err) {
			return mcp.CancelResult{}, formatAPIError(err)
		}
	}
	ctl, err := s.ensureLocalControl(ctx)
	if err != nil {
		return mcp.CancelResult{}, err
	}
	return ctl.CancelRun(ctx, handle)
}

// ListRuns implements [mcp.Control]. When a live daemon is reachable, it reads
// all runs from GET /api/v1/state; otherwise it merges local control runs with
// any active runs present in the on-disk live projection.
func (s *Service) ListRuns(ctx context.Context) ([]mcp.RunInfo, error) {
	if client, ok, err := s.liveClient(ctx); err != nil {
		return nil, err
	} else if ok {
		snap, err := client.State(ctx)
		if err == nil {
			out := make([]mcp.RunInfo, 0, len(snap.Runs))
			for _, run := range snap.Runs {
				out = append(out, runInfoFromDTO(run))
			}
			return out, nil
		}
		if !isTransportUnavailable(err) {
			return nil, formatAPIError(err)
		}
	}
	ctl, err := s.ensureLocalControl(ctx)
	if err != nil {
		return nil, err
	}
	runs, err := ctl.ListRuns(ctx)
	if err != nil {
		return nil, err
	}
	if s.opts.Config == nil {
		return runs, nil
	}
	seen := make(map[string]bool, len(runs))
	for _, r := range runs {
		seen[r.Handle.String()] = true
	}
	if live, alive, rerr := daemon.ReadLive(daemon.LivePath(s.opts.StateDir, s.opts.Config)); rerr == nil && alive {
		for _, r := range live.Runs {
			if r.IssueID == "" || seen[r.IssueID] || strings.HasPrefix(r.Phase, "stopped:") {
				continue
			}
			runs = append(runs, mcp.RunInfo{
				Handle:  mcp.NewRunHandle(r.IssueID),
				IssueID: r.IssueID,
				Status: mcp.RunStatus{
					IssueID:     r.IssueID,
					State:       parsePhaseState(r.Phase),
					Attempt:     r.Attempt,
					LastEventAt: r.UpdatedAt,
					WakeAt:      r.WakeAt,
				},
			})
		}
	}
	return runs, nil
}

func (s *Service) ensureLocalControl(ctx context.Context) (mcp.Control, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localControl != nil {
		return s.localControl, nil
	}
	if s.opts.Config == nil {
		return nil, errors.New("configuration is required")
	}
	ctl, release, err := daemon.OpenControl(ctx, daemon.Options{
		Config:   s.opts.Config,
		StateDir: s.opts.StateDir,
		Machine:  s.opts.Machine,
		Actor:    s.opts.Actor,
		Version:  s.opts.Version,
		Log:      s.opts.Log,
	})
	if err != nil {
		return nil, err
	}
	s.localControl = ctl
	s.releaseLocal = release
	return ctl, nil
}

// liveClient resolves the running daemon's client. extra options apply after
// the defaults and are ignored when a ClientFactory supplies the client.
func (s *Service) liveClient(ctx context.Context, extra ...stateapi.Option) (*stateapi.Client, bool, error) {
	if s.opts.ClientFactory != nil {
		c, err := s.opts.ClientFactory(ctx)
		if errors.Is(err, stateapi.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return c, c != nil, nil
	}
	if s.instance == "" {
		return nil, false, nil
	}
	ep, err := stateapi.Resolve(ctx, s.opts.StateDir, stateapi.Selector{Instance: s.instance})
	if errors.Is(err, stateapi.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	options := append([]stateapi.Option{stateapi.WithCacheTTL(0), stateapi.WithAttempts(1)}, extra...)
	client, err := stateapi.NewClient(ep, options...)
	if err != nil {
		return nil, false, err
	}
	return client, true, nil
}

func (s *Service) offlineDaemon() httpstate.Daemon {
	return httpstate.Daemon{
		Machine:    s.opts.Machine,
		Version:    s.opts.Version,
		ConfigPath: s.opts.ConfigPath,
		Actor:      s.opts.Actor,
	}
}

func isTransportUnavailable(err error) bool {
	var te *stateapi.TransportError
	return errors.As(err, &te)
}

func formatAPIError(err error) error {
	var se *stateapi.StatusError
	if errors.As(err, &se) && se.Envelope.Message != "" {
		return fmt.Errorf("%s", se.Envelope.Message)
	}
	return err
}

func runStatusFromIssue(resp httpstate.IssueResponse) mcp.RunStatus {
	st := mcp.RunStatus{
		IssueID: resp.Issue,
		State:   parseRunState(resp.State),
		Attempt: resp.Attempt,
		Outcome: resp.Summary,
	}
	if resp.LastEventAt != "" {
		if t, err := time.Parse(time.RFC3339, resp.LastEventAt); err == nil {
			st.LastEventAt = t
		}
	}
	if resp.WakeAt != "" {
		if t, err := time.Parse(time.RFC3339, resp.WakeAt); err == nil {
			st.WakeAt = t
		}
	}
	return st
}

func runInfoFromDTO(run httpstate.RunDTO) mcp.RunInfo {
	st := mcp.RunStatus{
		IssueID: run.Issue,
		State:   parseRunState(run.State),
		Attempt: run.Attempt,
	}
	if run.LastEventAt != "" {
		if t, err := time.Parse(time.RFC3339, run.LastEventAt); err == nil {
			st.LastEventAt = t
		}
	}
	return mcp.RunInfo{
		Handle:  mcp.NewRunHandle(run.Issue),
		IssueID: run.Issue,
		Status:  st,
	}
}

func parseRunState(name string) mcp.RunState {
	switch name {
	case "pending":
		return mcp.StatePending
	case "running":
		return mcp.StateRunning
	case "deferred":
		return mcp.StateDeferred
	case "settled":
		return mcp.StateSettled
	case "failed":
		return mcp.StateFailed
	case "canceled":
		return mcp.StateCanceled
	default:
		return mcp.StateRunning
	}
}

func parsePhaseState(phase string) mcp.RunState {
	switch {
	case phase == "claiming" || phase == "preparing":
		return mcp.StatePending
	case phase == "deferred":
		return mcp.StateDeferred
	case phase == "stopped: gate green":
		return mcp.StateSettled
	case phase == "stopped: closed externally" || phase == "stopped: recovered closed issue":
		return mcp.StateCanceled
	case strings.HasPrefix(phase, "stopped:") || phase == "interrupted":
		return mcp.StateFailed
	default:
		return mcp.StateRunning
	}
}

func randomKey(prefix string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}
