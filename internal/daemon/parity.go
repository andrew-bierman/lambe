package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// BuildStatusSnapshot builds the GET /api/v1/state snapshot from a direct
// tracker read without contacting a daemon. Both `lambe status --json` and
// offline MCP/ops fallback share this conversion.
func BuildStatusSnapshot(ctx context.Context, cfg *config.Config, id httpstate.Daemon, now time.Time) (httpstate.SnapshotResponse, error) {
	return statusDocument(ctx, cfg, id, now)
}

// ConfigSummary returns the non-secret runtime configuration summary shared
// across GET /api/v1/config, `lambe config show --json`, and `lambe_config`.
func ConfigSummary(cfg *config.Config, machine, actor string) httpstate.ConfigSummaryDTO {
	if cfg == nil {
		return httpstate.ConfigSummaryDTO{
			Machine:   machine,
			Actor:     actor,
			Trackers:  []httpstate.ConfigTrackerDTO{},
			Workflows: []httpstate.ConfigWorkflowDTO{},
		}
	}
	summary := httpstate.ConfigSummaryDTO{
		Machine:           cmp.Or(machine, cfg.Machine),
		Actor:             cmp.Or(actor, cfg.Actor),
		Harness:           cfg.Harness,
		WorkflowPath:      cfg.WorkflowPath,
		WorkspaceRoot:     cfg.WorkspaceRoot,
		Labels:            slices.Clone(cfg.Labels),
		StateAPIEnable:    cfg.StateAPI.Enable,
		StateAPIAddr:      cfg.StateAPI.Addr,
		MultiplexEnable:   cfg.Multiplexed(),
		RexEnable:         cfg.RexEnabled,
		TickSeconds:       cfg.Supervisor.TickSeconds,
		AttemptCap:        cfg.Supervisor.AttemptCap,
		StallAfterSeconds: int(cfg.Supervisor.StallAfter.Seconds()),
		Trackers:          make([]httpstate.ConfigTrackerDTO, 0, len(cfg.Trackers)),
		Workflows:         make([]httpstate.ConfigWorkflowDTO, 0, len(cfg.Workflows)),
	}
	for _, tr := range cfg.Trackers {
		summary.Trackers = append(summary.Trackers, httpstate.ConfigTrackerDTO{
			Name:         tr.Name,
			Type:         tr.Type,
			Path:         tr.Path,
			FormulaDir:   tr.FormulasDir(),
			WorkflowPath: tr.WorkflowPath,
		})
	}
	for _, wf := range cfg.Workflows {
		summary.Workflows = append(summary.Workflows, httpstate.ConfigWorkflowDTO{
			Name:    wf.Name,
			Label:   wf.Label,
			Path:    wf.Path,
			GateDir: wf.GateDir,
			Harness: wf.Harness,
		})
	}
	for _, h := range cfg.Hosts {
		summary.Hosts = append(summary.Hosts, httpstate.ConfigHostDTO{
			Name:          h.Name,
			Transport:     string(h.Transport),
			Target:        h.Target,
			Capabilities:  slices.Clone(h.Capabilities),
			MaxConcurrent: h.MaxConcurrent,
			StateDirs:     slices.Clone(h.StateDirs),
		})
	}
	return summary
}

// OrphanClaimsToHTTP converts symphony orphan claims into httpstate domain
// records so HTTP, CLI, and MCP share one DTO conversion.
func OrphanClaimsToHTTP(claims []symphony.OrphanClaim) []httpstate.OrphanClaim {
	out := make([]httpstate.OrphanClaim, 0, len(claims))
	for _, c := range claims {
		out = append(out, httpstate.OrphanClaim{
			Issue:            c.Issue,
			Owner:            c.Owner,
			Workspace:        c.Workspace,
			WorkspacePresent: c.WorkspacePresent,
			Since:            c.Since,
			Reason:           c.Reason,
		})
	}
	return out
}

// BuildHistory merges terminal projection rows, restart-archived attempts, and
// terminal registry runs into the grouped, newest-first history bounded at
// maxHistoryEntries.
func BuildHistory(live LiveSnapshot, runs []Run, asOf time.Time) httpstate.History {
	history := httpstate.History{AsOf: asOf}
	var attempts []httpstate.HistoryRun
	add := func(issue, title, phase, state string, attempt int, outcome string, at time.Time) {
		attempts = append(attempts, httpstate.HistoryRun{
			Issue:     issue,
			Title:     title,
			Phase:     phase,
			State:     state,
			Attempt:   attempt,
			Outcome:   outcome,
			UpdatedAt: at,
		})
	}
	for _, run := range live.History {
		add(run.IssueID, run.Title, run.Phase, "", run.Attempt, "", run.UpdatedAt)
	}
	for _, run := range live.Runs {
		if !strings.HasPrefix(run.Phase, "stopped:") {
			continue
		}
		add(run.IssueID, run.Title, run.Phase, "", run.Attempt, "", run.UpdatedAt)
	}
	for _, run := range runs {
		if runLive(run.State) {
			continue
		}
		add(run.IssueID, "", "", stateName(run.State), run.Attempt, run.Outcome, run.LastEventAt)
	}
	for _, group := range GroupHistory(attempts, func(r httpstate.HistoryRun) AttemptKey {
		return AttemptKey{Issue: r.Issue, Attempt: r.Attempt, Phase: r.Phase, At: r.UpdatedAt}
	}) {
		row := group[0]
		for _, g := range group {
			if row.Title == "" {
				row.Title = g.Title
			}
		}
		row.Attempts = make([]httpstate.HistoryAttempt, len(group))
		for i, g := range group {
			row.Attempts[i] = httpstate.HistoryAttempt{
				Attempt:   g.Attempt,
				Phase:     g.Phase,
				State:     g.State,
				Outcome:   g.Outcome,
				UpdatedAt: g.UpdatedAt,
			}
		}
		history.Runs = append(history.Runs, row)
	}
	if len(history.Runs) > maxHistoryEntries {
		history.Runs = history.Runs[:maxHistoryEntries]
	}
	return history
}

// ReadHistory builds grouped history from the on-disk live projection file
// when no daemon state API is serving. A missing projection yields an empty
// history with zero AsOf rather than an error.
func ReadHistory(stateDir string, cfg *config.Config, now time.Time) httpstate.History {
	snap, _, err := ReadLive(LivePath(stateDir, cfg))
	if err != nil {
		return httpstate.History{}
	}
	return BuildHistory(snap, nil, now)
}

// ReadQueue reads dispatch readiness directly from the configured primary
// tracker using the same queue-lane rules as the daemon report cache and TUI.
func ReadQueue(ctx context.Context, cfg *config.Config, actor string) (httpstate.Queue, error) {
	if len(cfg.Trackers) == 0 {
		return httpstate.Queue{}, errors.New("no trackers configured")
	}
	ctx, release := tracker.WithReadSnapshotScope(ctx)
	defer release()
	local, err := OpenTracker(cfg.Trackers[0], "", actor)
	if err != nil {
		return httpstate.Queue{}, fmt.Errorf("open tracker %s: %w", cfg.Trackers[0].Name, err)
	}
	labels, routeLabels := queueLanes(cfg)
	rows, err := tracker.QueueReadiness(ctx, local, labels, routeLabels)
	if err != nil {
		return httpstate.Queue{}, err
	}
	queue := httpstate.Queue{AsOf: time.Now(), Rows: make([]httpstate.QueueRow, 0, len(rows))}
	if counter, ok := local.(tracker.StatusCounter); ok {
		if counts, err := counter.StatusCounts(ctx); err == nil {
			queue.StatusCounts = counts
		}
	}
	for _, row := range rows {
		qr := httpstate.QueueRow{
			ID:      row.ID,
			Title:   row.Title,
			Reason:  row.Reason,
			Blocked: row.Blocked,
		}
		for _, b := range row.Blockers {
			qr.Blockers = append(qr.Blockers, httpstate.QueueBlocker{ID: b.ID, Title: b.Title})
		}
		queue.Rows = append(queue.Rows, qr)
	}
	return queue, nil
}

// ReadIssueState resolves one issue's detail without contacting a running
// daemon: first from the on-disk live projection (active runs, then archived
// history), then falling back to a direct tracker report read.
func ReadIssueState(ctx context.Context, cfg *config.Config, stateDir, machine, actor, id string) (httpstate.IssueState, bool, error) {
	stall := config.DefaultStallAfter
	if cfg != nil && cfg.Supervisor.StallAfter > 0 {
		stall = cfg.Supervisor.StallAfter
	}
	if cfg != nil {
		if snap, alive, err := ReadLive(LivePath(stateDir, cfg)); err == nil {
			for _, section := range [][]LiveRun{snap.Runs, snap.History} {
				for _, run := range section {
					if run.IssueID != id {
						continue
					}
					state := phaseToState(run.Phase)
					st := httpstate.IssueState{
						ID:           run.IssueID,
						State:        state,
						Attempt:      run.Attempt,
						Session:      run.Thread,
						LastEvent:    run.UpdatedAt,
						Phase:        run.Phase,
						Turn:         run.Turn,
						Thread:       run.Thread,
						Workflow:     run.Workflow,
						WakeAt:       run.WakeAt,
						LastGate:     run.LastGate,
						Tail:         run.Tail,
						Machine:      machine,
						Actor:        actor,
						LastActivity: run.LastActivityAt,
						StallAfter:   stall,
					}
					if alive {
						st.Stalled = stalledRun(st.State, st.Phase, st.LastActivity, st.LastEvent, time.Now(), stall)
					}
					return st, true, nil
				}
			}
		}
	}
	if cfg == nil || len(cfg.Trackers) == 0 {
		return httpstate.IssueState{}, false, nil
	}
	rep, err := readReport(ctx, cfg, machine)
	if err != nil {
		return httpstate.IssueState{}, false, err
	}
	for _, active := range rep.Active {
		if active.Issue == id {
			return httpstate.IssueState{
				ID:         active.Issue,
				State:      stateName(mcp.StateRunning),
				Attempt:    active.Attempt,
				Session:    active.Session,
				Machine:    machine,
				Actor:      cmp.Or(active.Assignee, actor),
				Summary:    "in progress (tracker read)",
				StallAfter: stall,
			}, true, nil
		}
	}
	for _, deferred := range rep.Deferred {
		if deferred.Issue == id {
			return httpstate.IssueState{
				ID:         deferred.Issue,
				State:      stateName(mcp.StateDeferred),
				WakeAt:     deferred.WakeAt,
				Summary:    deferred.Reason,
				Machine:    machine,
				Actor:      actor,
				StallAfter: stall,
			}, true, nil
		}
	}
	return httpstate.IssueState{}, false, nil
}

func phaseToState(phase string) string {
	switch {
	case phase == "claiming" || phase == "preparing":
		return stateName(mcp.StatePending)
	case phase == "running" || phase == "gating" || phase == "retry":
		return stateName(mcp.StateRunning)
	case phase == "deferred":
		return stateName(mcp.StateDeferred)
	case phase == "stopped: gate green":
		return stateName(mcp.StateSettled)
	case phase == "stopped: closed externally" || phase == "stopped: recovered closed issue":
		return stateName(mcp.StateCanceled)
	case strings.HasPrefix(phase, "stopped:") || phase == "interrupted":
		return stateName(mcp.StateFailed)
	default:
		return stateName(mcp.StateRunning)
	}
}

func (d *Daemon) configSummary(_ context.Context) (httpstate.ConfigSummaryDTO, error) {
	return ConfigSummary(d.config(), d.opts.Machine, d.opts.Actor), nil
}

func (d *Daemon) listClaims(ctx context.Context) ([]httpstate.OrphanClaim, time.Time, error) {
	if d.primary == nil {
		return nil, time.Time{}, httpstate.ErrClaimsUnavailable
	}
	claims, err := ListOrphanClaims(ctx, d.primary, d.opts.StateDir, d.config())
	if err != nil {
		return nil, time.Time{}, err
	}
	return OrphanClaimsToHTTP(claims), time.Now(), nil
}

func (d *Daemon) releaseClaim(ctx context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	if d.primary == nil {
		return httpstate.ClaimReleaseResponse{}, httpstate.ErrClaimsUnavailable
	}
	if err := ReleaseOrphanClaim(ctx, d.primary, d.opts.StateDir, d.config(), req.Issue, req.Force); err != nil {
		if errors.Is(err, ErrClaimReleaseRefused) {
			return httpstate.ClaimReleaseResponse{}, fmt.Errorf("%w: %w", httpstate.ErrClaimReleaseInvalid, err)
		}
		return httpstate.ClaimReleaseResponse{}, err
	}
	return httpstate.ClaimReleaseResponse{
		Issue:    req.Issue,
		Released: true,
		Forced:   req.Force,
	}, nil
}

func (d *Daemon) spawnRunHTTP(ctx context.Context, req httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error) {
	if d.primary == nil || d.asm.Registry == nil {
		return httpstate.RunSpawnResponse{}, httpstate.ErrControlUnavailable
	}
	ctl := d.Control()
	handle, err := ctl.SpawnRun(ctx, mcp.RunSpec{
		IssueID:   req.IssueID,
		Prompt:    req.Prompt,
		Workspace: req.Workspace,
		Depth:     req.CallerDepth,
	})
	if err != nil {
		var depthErr *mcp.DepthError
		switch {
		case errors.As(err, &depthErr):
			return httpstate.RunSpawnResponse{}, fmt.Errorf("%w: %w", httpstate.ErrRunDepthRefused, err)
		case errors.Is(err, ErrRunControlRefused):
			return httpstate.RunSpawnResponse{}, fmt.Errorf("%w: %w", httpstate.ErrRunInvalid, err)
		default:
			return httpstate.RunSpawnResponse{}, err
		}
	}
	st, err := ctl.RunStatus(ctx, handle)
	if err != nil {
		st = mcp.RunStatus{State: mcp.StatePending}
	}
	return httpstate.RunSpawnResponse{
		Handle:  handle.String(),
		IssueID: cmp.Or(st.IssueID, req.IssueID),
		Status:  cmp.Or(st.State.String(), mcp.StatePending.String()),
	}, nil
}

func (d *Daemon) cancelRunHTTP(ctx context.Context, req httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error) {
	if d.asm.Registry == nil {
		return httpstate.RunCancelResponse{}, httpstate.ErrControlUnavailable
	}
	h, err := mcp.ParseRunHandle(req.Handle)
	if err != nil {
		return httpstate.RunCancelResponse{}, fmt.Errorf("%w: %w", httpstate.ErrRunInvalid, err)
	}
	res, err := d.Control().CancelRun(ctx, h)
	if err != nil {
		switch {
		case errors.Is(err, ErrUnknownRun):
			return httpstate.RunCancelResponse{}, fmt.Errorf("%w: %w", httpstate.ErrRunNotFound, err)
		case errors.Is(err, ErrRunControlRefused):
			return httpstate.RunCancelResponse{}, fmt.Errorf("%w: %w", httpstate.ErrRunInvalid, err)
		default:
			return httpstate.RunCancelResponse{}, err
		}
	}
	return httpstate.RunCancelResponse{
		Handle:  h.String(),
		State:   res.State.String(),
		Outcome: res.Outcome,
	}, nil
}

// MCPServer builds an MCP server backed directly by this daemon's live run
// control and operator state surface (both stdio and HTTP /mcp share this).
func (d *Daemon) MCPServer(opts mcp.Options) *mcp.Server {
	if opts.Version == "" {
		opts.Version = d.opts.Version
	}
	if opts.Operations == nil {
		opts.Operations = &daemonMCPOps{d: d, src: d.stateSourceAdapter()}
	}
	return mcp.New(d.Control(), opts)
}

type daemonMCPOps struct {
	d   *Daemon
	src *StateSourceAdapter
}

var _ mcp.Operations = (*daemonMCPOps)(nil)

func (o *daemonMCPOps) State(_ context.Context) (httpstate.SnapshotResponse, error) {
	return httpstate.NewSnapshotResponse(o.src.Snapshot(), o.src.Identity(), time.Now()), nil
}

func (o *daemonMCPOps) Queue(_ context.Context) (httpstate.QueueResponse, error) {
	return httpstate.NewQueueResponse(o.src.Queue(), o.src.Identity()), nil
}

func (o *daemonMCPOps) History(_ context.Context) (httpstate.HistoryResponse, error) {
	return httpstate.NewHistoryResponse(o.src.History(), o.src.Identity()), nil
}

func (o *daemonMCPOps) Issue(_ context.Context, id string) (httpstate.IssueResponse, error) {
	st, ok := o.src.Issue(id)
	if !ok {
		return httpstate.IssueResponse{}, fmt.Errorf("unknown issue %q", id)
	}
	return httpstate.NewIssueResponse(id, st, o.src.Identity(), time.Now()), nil
}

func (o *daemonMCPOps) Config(ctx context.Context) (httpstate.ConfigResponse, error) {
	cfg, err := o.src.Config(ctx)
	if err != nil {
		return httpstate.ConfigResponse{}, err
	}
	return httpstate.NewConfigResponse(cfg, o.src.Identity()), nil
}

func (o *daemonMCPOps) Claims(ctx context.Context) (httpstate.ClaimsResponse, error) {
	claims, asOf, err := o.src.Claims(ctx)
	if err != nil {
		return httpstate.ClaimsResponse{}, err
	}
	return httpstate.NewClaimsResponse(claims, asOf, o.src.Identity(), time.Now()), nil
}

func (o *daemonMCPOps) ReleaseClaim(ctx context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	resp, err := o.src.ReleaseClaim(ctx, req)
	if err != nil {
		return httpstate.ClaimReleaseResponse{}, err
	}
	resp.SchemaVersion = httpstate.SchemaVersion
	resp.Daemon = httpstate.DaemonDTO(o.src.Identity())
	return resp, nil
}

func (o *daemonMCPOps) Refresh(_ context.Context) (httpstate.RefreshResponse, error) {
	queued := o.src.Refresh()
	return httpstate.RefreshResponse{
		SchemaVersion: httpstate.SchemaVersion,
		Daemon:        httpstate.DaemonDTO(o.src.Identity()),
		Accepted:      true,
		Queued:        queued,
		Coalesced:     !queued,
	}, nil
}

func (o *daemonMCPOps) Enqueue(ctx context.Context, req httpstate.EnqueueRequest, idempotencyKey string) (httpstate.EnqueueResponse, error) {
	apply := req.DryRun != nil && !*req.DryRun
	if apply && idempotencyKey == "" {
		token, err := newStateAPIToken()
		if err != nil {
			return httpstate.EnqueueResponse{}, err
		}
		idempotencyKey = "mcp-" + token
	}
	resp, err := o.src.Enqueue(ctx, req, idempotencyKey)
	if err != nil {
		return httpstate.EnqueueResponse{}, err
	}
	resp.SchemaVersion = httpstate.SchemaVersion
	return resp, nil
}

func (o *daemonMCPOps) Instances(_ context.Context) (mcp.InstancesResult, error) {
	stateDir := o.d.opts.StateDir
	source := string(StateDirDefault)
	if envDir, envSrc := ResolveStateDir(); envSrc == StateDirEnv && envDir == stateDir {
		source = string(StateDirEnv)
	}
	entries, err := listDescriptorEntries(stateDir)
	if err != nil {
		return mcp.InstancesResult{}, err
	}
	_, statErr := os.Stat(stateDir)
	return mcp.InstancesResult{
		StateDir:    stateDir,
		Source:      source,
		Exists:      statErr == nil,
		LiveDir:     filepath.Join(stateDir, "live"),
		Descriptors: entries,
	}, nil
}

// listDescriptorEntries mirrors stateapi.List's validation rules without
// introducing an import cycle with internal/stateapi. Bearer tokens are
// validated for presence and immediately discarded.
func listDescriptorEntries(stateDir string) ([]mcp.InstanceEntry, error) {
	liveDir := filepath.Join(stateDir, "live")
	ents, err := os.ReadDir(liveDir)
	if errors.Is(err, fs.ErrNotExist) {
		return []mcp.InstanceEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []mcp.InstanceEntry{}
	for _, e := range ents {
		if ok, _ := filepath.Match("stateapi-*.json", e.Name()); !ok || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(liveDir, e.Name())
		entry, ok := readDescriptorEntry(path)
		if !ok {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

func readDescriptorEntry(path string) (mcp.InstanceEntry, bool) {
	f, err := os.Open(path) // #nosec G304 -- enumerated from daemon state dir
	if err != nil {
		return mcp.InstanceEntry{}, false
	}
	defer func() { _ = f.Close() }()
	const maxBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return mcp.InstanceEntry{}, false
	}
	var d StateAPIDescriptor
	if err := json.Unmarshal(data, &d); err != nil {
		return mcp.InstanceEntry{}, false
	}
	if d.SchemaVersion != StateAPIDescriptorSchemaVersion || d.Instance == "" || d.BearerToken == "" || !isLiteralLoopback(d.Addr) {
		return mcp.InstanceEntry{}, false
	}
	if d.Identity != "" {
		id, idErr := proc.ProcessIdentity(d.PID)
		if idErr != nil || id != d.Identity {
			return mcp.InstanceEntry{}, false
		}
	}
	return mcp.InstanceEntry{
		Path:       path,
		Instance:   d.Instance,
		Addr:       d.Addr,
		PID:        d.PID,
		Version:    d.Version,
		ConfigPath: d.ConfigPath,
		StartedAt:  d.StartedAt,
	}, true
}

func isLiteralLoopback(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}
