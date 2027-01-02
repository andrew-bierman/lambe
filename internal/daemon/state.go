package daemon

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// ReportCache holds the morning report as of the daemon's last tick, so the
// read-only HTTP state surface can serve tracker-derived sections
// (needs-human, gate rejections) without a tracker read per request. It is
// safe for concurrent use.
type ReportCache struct {
	mu  sync.RWMutex
	rep Report
	at  time.Time
}

// Store replaces the cached report and stamps the read time.
func (c *ReportCache) Store(rep Report) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rep = rep
	c.at = time.Now()
}

// Load returns the cached report and when it was taken. The zero Report is
// returned before the first tick.
func (c *ReportCache) Load() (Report, time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rep, c.at
}

// StateSourceAdapter implements httpstate.StateSource over daemon state:
// live runs come from the run registry, tracker-derived sections from the
// report cache, operator phases and gate rejections from the live
// projection file, and Refresh pokes the daemon for a prompt
// re-evaluation. It is safe for concurrent use.
type StateSourceAdapter struct {
	registry       *RunRegistry
	reports        *ReportCache
	poke           func() bool
	enqueue        func(context.Context, httpstate.EnqueueRequest, string) (httpstate.EnqueueResponse, error)
	actFn          func(context.Context, httpstate.ActionRequest, string) (httpstate.ActionResponse, error)
	configFn       func(context.Context) (httpstate.ConfigSummaryDTO, error)
	claimsFn       func(context.Context) ([]httpstate.OrphanClaim, time.Time, error)
	releaseClaimFn func(context.Context, httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error)
	spawnRunFn     func(context.Context, httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error)
	cancelRunFn    func(context.Context, httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error)
	quotaFn        func(context.Context, httpstate.QuotaRequest) (httpstate.QuotaSummary, error)

	// info is the daemon identity block served with every response; zero
	// until Identify wires it.
	info httpstate.Daemon
	// livePath is the live projection file backing the phase overlays, the
	// gate-rejection derivation, and the history merge; empty disables
	// those reads.
	livePath string
	// stallAfter reads the stall threshold per call so a config reload
	// applies live; nil means the default.
	stallAfter func() time.Duration
}

// Compile-time check that StateSourceAdapter satisfies the HTTP state seam.
var _ httpstate.StateSource = (*StateSourceAdapter)(nil)

// NewStateSource builds the adapter. poke, when non-nil, is the advisory
// refresh hook the daemon wires to an immediate background tick.
func NewStateSource(registry *RunRegistry, reports *ReportCache, poke func() bool) *StateSourceAdapter {
	return &StateSourceAdapter{registry: registry, reports: reports, poke: poke}
}

// Identify stamps the daemon identity facts served with every response.
// PID and process identity are taken from the serving process; machine,
// version, and config path come from the daemon's configuration.
func (a *StateSourceAdapter) Identify(machine, version, configPath string) {
	a.info = httpstate.Daemon{
		PID:        os.Getpid(),
		Machine:    machine,
		Version:    version,
		ConfigPath: configPath,
	}
	if id, err := proc.ProcessIdentity(os.Getpid()); err == nil {
		a.info.Identity = id
	}
}

// SetActor stamps the daemon's tracker identity served with every response.
func (a *StateSourceAdapter) SetActor(actor string) { a.info.Actor = actor }

// SetStallAfter wires the stall threshold getter (supervisor.stall_after).
func (a *StateSourceAdapter) SetStallAfter(f func() time.Duration) { a.stallAfter = f }

// stallThreshold resolves the current stall threshold, never non-positive.
func (a *StateSourceAdapter) stallThreshold() time.Duration {
	if a.stallAfter != nil {
		if d := a.stallAfter(); d > 0 {
			return d
		}
	}
	return config.DefaultStallAfter
}

// stalledRun is the one stall verdict: a running run (not deferred, not
// finished) whose freshest sign of life -- agent activity or supervisor
// progress -- is older than the threshold.
func stalledRun(state, phase string, activity, event, now time.Time, after time.Duration) bool {
	if state != stateName(mcp.StateRunning) || strings.HasPrefix(phase, "stopped:") {
		return false
	}
	last := activity
	if event.After(last) {
		last = event
	}
	return !last.IsZero() && now.Sub(last) > after
}

// WatchLive points the adapter at the daemon's live projection file, the
// source of the operator phases, gate rejections, and restart history. The
// file is written by the projection's own flusher; reads degrade to
// "unknown" when it is missing or unreadable.
func (a *StateSourceAdapter) WatchLive(path string) {
	a.livePath = path
}

// Identity implements StateSource, returning the daemon identity block
// stamped by Identify.
func (a *StateSourceAdapter) Identity() httpstate.Daemon { return a.info }

// readProjection reads the live projection file; a missing or unreadable
// projection yields the zero value, degrading everything it feeds to
// "unknown" rather than an error a viewer surface would have to handle.
func (a *StateSourceAdapter) readProjection() LiveSnapshot {
	if a.livePath == "" {
		return LiveSnapshot{}
	}
	snap, _, err := ReadLive(a.livePath)
	if err != nil {
		return LiveSnapshot{}
	}
	return snap
}

// projectionIndex maps the projection's runs by issue for phase overlays.
func projectionIndex(snap LiveSnapshot) map[string]LiveRun {
	if len(snap.Runs) == 0 {
		return nil
	}
	byIssue := make(map[string]LiveRun, len(snap.Runs))
	for _, run := range snap.Runs {
		byIssue[run.IssueID] = run
	}
	return byIssue
}

// gateRejectionPhase reports whether an operator phase marks a run the
// completion gate rejected outright.
func gateRejectionPhase(phase string) bool {
	return phase == "stopped: gate red" || phase == "stopped: gate escalation"
}

// maxHistoryEntries bounds the history merge; it matches the projection's
// own retained-history bound.
const maxHistoryEntries = 100

// Snapshot returns the full supervised state: live runs in registration
// order, the earliest armed wake as the supervisor wake time, and the
// cached needs-human section. Gate rejections come from the live
// projection's own records — the last gate output and the moment the
// projection recorded the stop — and carry a gate kind or timestamp only
// when those records actually have one.
func (a *StateSourceAdapter) Snapshot() httpstate.Snapshot {
	snap := httpstate.Snapshot{RunsAsOf: time.Now()}
	var wake time.Time
	live := a.readProjection()
	byIssue := projectionIndex(live)
	after := a.stallThreshold()
	snap.TickAt, snap.StallAfter = live.TickAt, after
	totals, limits := a.registry.usage.snapshot(snap.RunsAsOf)
	snap.Totals = totals
	if limits != nil {
		snap.RateLimits = &httpstate.RateLimits{
			ID: limits.ID, Name: limits.Name, ReachedType: limits.ReachedType,
			Primary: (*httpstate.RateLimitWindow)(limits.Primary), Secondary: (*httpstate.RateLimitWindow)(limits.Secondary),
		}
	}
	for _, run := range a.registry.List() {
		entry := httpstate.Run{
			Issue:      run.IssueID,
			Identifier: run.Identifier,
			Session:    run.Session,
			Attempt:    run.Attempt,
			State:      stateName(run.State),
			LastEvent:  run.LastEventAt,
		}
		entry.Machine, entry.Actor = a.info.Machine, a.info.Actor
		if projected, ok := byIssue[run.IssueID]; ok {
			entry.Phase = projected.Phase
			entry.Workflow = projected.Workflow
			entry.LastActivity = projected.LastActivityAt
		}
		entry.Stalled = stalledRun(entry.State, entry.Phase, entry.LastActivity, run.LastEventAt, snap.RunsAsOf, after)
		snap.Runs = append(snap.Runs, entry)
		if run.WakeAt.IsZero() {
			continue
		}
		if wake.IsZero() || run.WakeAt.Before(wake) {
			wake = run.WakeAt
		}
	}
	snap.WakeAt = wake

	if a.reports != nil {
		rep, at := a.reports.Load()
		snap.NeedsHumanAsOf = at
		for _, nh := range rep.NeedsHuman {
			item := httpstate.NeedsHuman{
				Issue:  nh.Issue,
				Title:  nh.Title,
				Reason: nh.Reason,
				Detail: nh.LastGateOutput,
				Since:  nh.Since,
			}
			for _, f := range nh.Findings {
				item.Findings = append(item.Findings, httpstate.ReviewFinding{
					Severity:   f.Severity,
					File:       f.File,
					Line:       f.Line,
					Message:    f.Message,
					Suggestion: f.Suggestion,
				})
			}
			snap.NeedsHuman = append(snap.NeedsHuman, item)
		}
	}
	// Recent gate rejections derive from the projection's own records:
	// gate-stopped rows carry the last gate output and the row's last
	// update — the moment the rejection was observed. No gate kind exists
	// in those records, so none is served; times come only from records.
	// Their as_of is the projection read, never the tracker cache stamp.
	snap.GateRejectionsAsOf = snap.RunsAsOf
	for _, section := range [][]LiveRun{live.Runs, live.History} {
		for _, run := range section {
			if !gateRejectionPhase(run.Phase) {
				continue
			}
			snap.GateRejections = append(snap.GateRejections, httpstate.GateRejection{
				Issue:  run.IssueID,
				Reason: run.LastGate,
				At:     run.UpdatedAt,
			})
		}
	}
	sort.SliceStable(snap.GateRejections, func(i, j int) bool {
		return snap.GateRejections[i].At.Before(snap.GateRejections[j].At)
	})
	return snap
}

// Queue returns the cached readiness projection: the daemon's canonical
// tracker read of the configured label lanes, taken outside the request
// path and shared with the status projection.
func (a *StateSourceAdapter) Queue() httpstate.Queue {
	queue := httpstate.Queue{}
	if a.reports == nil {
		return queue
	}
	rep, at := a.reports.Load()
	queue.AsOf = at
	queue.StatusCounts = rep.StatusCounts
	for _, row := range rep.Queue {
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
	return queue
}

// History merges the live projection's terminal rows and restart-archived
// attempts with the registry's terminal rows and groups them per issue: one
// row per issue showing its latest attempt (see GroupHistory), with the
// attempt list behind it, newest row first, bounded at maxHistoryEntries.
// Restart-archived rows arrive with the operator phase "interrupted";
// terminal live rows keep their stop phase.
func (a *StateSourceAdapter) History() httpstate.History {
	return BuildHistory(a.readProjection(), a.registry.List(), time.Now())
}

// Issue returns one issue's state from the live registry, enriched with the
// projection's operator phase, turn, workflow, last gate preview, and
// output tail; issues only known to the cached report report their tracker
// status. The second return is false when the issue is unknown to both.
func (a *StateSourceAdapter) Issue(id string) (httpstate.IssueState, bool) {
	if run, ok := a.registry.find(id); ok {
		id = run.IssueID
		st := httpstate.IssueState{
			ID: id, Identifier: run.Identifier,
			State:     stateName(run.State),
			Attempt:   run.Attempt,
			Session:   run.Session,
			LastEvent: run.LastEventAt,
			Summary:   run.Outcome,
			Thread:    run.Session,
			Workspace: run.Workspace,
			WakeAt:    run.WakeAt,
			Tail:      run.Tail,
			Machine:   a.info.Machine,
			Actor:     a.info.Actor,
		}
		st.StallAfter = a.stallThreshold()
		// The projection carries the supervision vocabulary the registry
		// does not; the file read is the projection's own flush cadence.
		if projected, ok := projectionIndex(a.readProjection())[id]; ok {
			st.Phase = projected.Phase
			st.Turn = projected.Turn
			st.Workflow = projected.Workflow
			st.LastGate = projected.LastGate
			if projected.Thread != "" {
				st.Thread = projected.Thread
			}
			if st.Session == "" {
				st.Session = projected.Thread
			}
			if st.Tail == "" {
				st.Tail = projected.Tail
			}
			if st.WakeAt.IsZero() {
				st.WakeAt = projected.WakeAt
			}
			st.LastActivity = projected.LastActivityAt
		}
		st.Stalled = stalledRun(st.State, st.Phase, st.LastActivity, run.LastEventAt, time.Now(), st.StallAfter)
		return st, true
	}
	if a.reports != nil {
		rep, _ := a.reports.Load()
		for _, active := range rep.Active {
			if active.Issue == id {
				return httpstate.IssueState{
					State:     "running",
					Attempt:   active.Attempt,
					Session:   active.Session,
					LastEvent: time.Now().Add(-active.LastFrameAge),
					Summary:   "in progress (pre-tick view)",
				}, true
			}
		}
		for _, d := range rep.Deferred {
			if d.Issue == id {
				return httpstate.IssueState{
					State:     "deferred",
					Attempt:   0,
					LastEvent: time.Now(),
					Summary:   d.Reason,
				}, true
			}
		}
	}
	return httpstate.IssueState{}, false
}

// Refresh requests a background cycle and reports whether it queued a new one.
func (a *StateSourceAdapter) Refresh() bool {
	return a.poke != nil && a.poke()
}

// Act previews or applies an operator action through the daemon.
func (a *StateSourceAdapter) Act(ctx context.Context, req httpstate.ActionRequest, key string) (httpstate.ActionResponse, error) {
	if a.actFn == nil {
		return httpstate.ActionResponse{}, httpstate.NewActionError(httpstate.CodeUnsupported, "this daemon does not take actions")
	}
	return a.actFn(ctx, req, key)
}

// Enqueue previews or applies a workflow assignment through the daemon.
func (a *StateSourceAdapter) Enqueue(ctx context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	if a.enqueue == nil {
		return httpstate.EnqueueResponse{}, httpstate.ErrEnqueueUnavailable
	}
	return a.enqueue(ctx, req, key)
}

// Config returns the daemon's non-secret runtime configuration summary.
func (a *StateSourceAdapter) Config(ctx context.Context) (httpstate.ConfigSummaryDTO, error) {
	if a.configFn == nil {
		return httpstate.ConfigSummaryDTO{}, httpstate.ErrConfigUnavailable
	}
	return a.configFn(ctx)
}

// Claims lists orphaned tracker claims recorded on disk for this daemon.
func (a *StateSourceAdapter) Claims(ctx context.Context) ([]httpstate.OrphanClaim, time.Time, error) {
	if a.claimsFn == nil {
		return nil, time.Time{}, httpstate.ErrClaimsUnavailable
	}
	return a.claimsFn(ctx)
}

// ReleaseClaim explicitly releases one orphaned claim through the daemon.
func (a *StateSourceAdapter) ReleaseClaim(ctx context.Context, req httpstate.ClaimReleaseRequest) (httpstate.ClaimReleaseResponse, error) {
	if a.releaseClaimFn == nil {
		return httpstate.ClaimReleaseResponse{}, httpstate.ErrClaimsUnavailable
	}
	return a.releaseClaimFn(ctx, req)
}

// SpawnRun registers a new supervised run through the daemon's control seam.
func (a *StateSourceAdapter) SpawnRun(ctx context.Context, req httpstate.RunSpawnRequest) (httpstate.RunSpawnResponse, error) {
	if a.spawnRunFn == nil {
		return httpstate.RunSpawnResponse{}, httpstate.ErrControlUnavailable
	}
	return a.spawnRunFn(ctx, req)
}

// CancelRun requests a best-effort cancel through the daemon's control seam.
func (a *StateSourceAdapter) CancelRun(ctx context.Context, req httpstate.RunCancelRequest) (httpstate.RunCancelResponse, error) {
	if a.cancelRunFn == nil {
		return httpstate.RunCancelResponse{}, httpstate.ErrControlUnavailable
	}
	return a.cancelRunFn(ctx, req)
}

// Quota returns cached read-only host quota and optional long-TTL offline spend telemetry.
func (a *StateSourceAdapter) Quota(ctx context.Context, req httpstate.QuotaRequest) (httpstate.QuotaSummary, error) {
	if a.quotaFn == nil {
		return httpstate.QuotaSummary{}, httpstate.ErrQuotaUnavailable
	}
	return a.quotaFn(ctx, req)
}

// StateAPIDescriptorSchemaVersion is the version of the descriptor
// document itself, independent of the HTTP wire schema it points at.
const StateAPIDescriptorSchemaVersion = 1

// StateAPIDescriptor is the per-instance discovery document an enabled
// daemon publishes under the state dir's live directory. Clients enumerate
// stateapi-*.json files and skip stale entries (pid/identity mismatch);
// they never delete descriptors — the owning daemon removes its file at
// shutdown, before releasing the instance lock. The document carries the
// bearer token, so it is written 0600 into the 0700 live directory.
type StateAPIDescriptor struct {
	// SchemaVersion is the version of this descriptor document.
	SchemaVersion int `json:"schema_version"`
	// Instance is the daemon instance name: the lock name without its
	// .lock suffix.
	Instance string `json:"instance"`
	// Store is the store's name in a multiplexed daemon; empty otherwise.
	Store string `json:"store,omitempty"`
	// Addr is the bound host:port the state API answers on.
	Addr string `json:"addr"`
	// BearerToken authenticates every request to the state API. It lives
	// here and nowhere else: never in logs, the config summary, or error
	// strings.
	BearerToken string `json:"bearer_token"`
	// PID is the daemon's process id.
	PID int `json:"pid"`
	// Identity identifies this process incarnation (pid alone is
	// recyclable); empty when the platform cannot provide one.
	Identity string `json:"identity,omitempty"`
	// Version is the daemon build version.
	Version string `json:"version"`
	// ConfigPath is the configuration file the daemon loaded; empty when
	// it ran without one.
	ConfigPath string `json:"config_path,omitempty"`
	// StartedAt is when the daemon started, RFC 3339 in UTC.
	StartedAt string `json:"started_at"`
}

// StateAPIPath returns the per-instance descriptor path under stateDir.
// The file name derives from InstanceLockName, so disjoint configurations
// running under one shared state directory publish distinct files that
// clients can simply enumerate — never a merged document, and no client
// ever rebuilds a lock-name hash.
func StateAPIPath(stateDir string, cfg *config.Config) string {
	instance := strings.TrimSuffix(InstanceLockName(cfg), ".lock")
	return filepath.Join(stateDir, "live", "stateapi-"+instance+".json")
}

// WriteStateAPIDescriptor atomically publishes the descriptor at path,
// following the live-view write pattern: a 0600 temp file in the target
// directory, renamed into place.
func WriteStateAPIDescriptor(path string, d StateAPIDescriptor) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The descriptor is the bearer token's delivery vehicle (KTD3): the
	// secret rides in a 0600 file inside the 0700 live directory, and
	// nowhere else.
	data, err := json.Marshal(d) //nolint:gosec // G117: intentional secret delivery via the 0600 descriptor file
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".stateapi-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// newStateAPIToken generates the per-start bearer token: 32 random bytes
// from crypto/rand, base64url-encoded without padding.
func newStateAPIToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// stateAPISurface holds the wired HTTP state surface for one daemon life:
// the bound server and the descriptor it published. A nil surface (and a
// nil-tolerant method set) means the surface never started.
type stateAPISurface struct {
	server     *httpstate.Server
	descriptor string
	// unregister removes a multiplexed store's routes from the shared
	// listener; nil when the surface owns its server.
	unregister func()
	// once makes shutdown idempotent: Run registers a deferred teardown
	// for its startup-failure returns and the graceful path calls this
	// again; the Once collapses them into one execution.
	once sync.Once
}

// shutdown stops advertising and then stops serving: the descriptor is
// removed first, so a client never resolves a listener that is already
// gone. It is safe to call more than once. Run releases the instance lock
// only after every caller has returned, which keeps the descriptor removal
// ahead of the lock release on both the graceful and the startup-failure
// path.
func (s *stateAPISurface) shutdown(ctx context.Context, log *slog.Logger) {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.descriptor != "" {
			if err := os.Remove(s.descriptor); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Warn("stateapi descriptor removal failed", "path", s.descriptor, "error", err)
			}
		}
		if s.unregister != nil {
			s.unregister()
		}
		if s.server != nil {
			if err := s.server.Shutdown(ctx); err != nil {
				log.Warn("stateapi shutdown incomplete", "error", err)
			}
		}
	})
}
