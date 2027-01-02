package symphony

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// unreadableSuffix is added to the name of a checkpoint set aside because it
// could not be used, so that nothing overwrites it.
const unreadableSuffix = ".unreadable"

// ErrWorkspaceRootChanged prevents restarting saved work under a different root.
var ErrWorkspaceRootChanged = errors.New("workspace root differs from saved checkpoint")

// maxCheckpointBytes bounds a checkpoint read from disk. It only guards
// against a runaway file: a checkpoint holds unbounded gate and agent output,
// and one that was written must be readable again.
const maxCheckpointBytes = 1 << 30

type checkpointPhase string

const (
	checkpointClaiming    checkpointPhase = "claiming"
	checkpointRunning     checkpointPhase = "running"
	checkpointPreparing   checkpointPhase = "preparing"
	checkpointRetry       checkpointPhase = "retry"
	checkpointGate        checkpointPhase = "gating"
	checkpointDeferred    checkpointPhase = "deferred"
	checkpointInterrupted checkpointPhase = "interrupted"
	checkpointLegacy      checkpointPhase = "legacy-blocked"
)

type checkpoint struct {
	Version       int             `json:"version"`
	Phase         checkpointPhase `json:"phase"`
	Issue         tracker.Issue   `json:"issue"`
	Workflow      *Workflow       `json:"workflow"`
	Attempt       int             `json:"attempt"`
	Turn          int             `json:"turn"`
	Thread        string          `json:"thread,omitempty"`
	ThreadHarness string          `json:"thread_harness,omitempty"`
	LastGate      string          `json:"last_gate,omitempty"`
	GateOutput    string          `json:"gate_output,omitempty"`
	Key           string          `json:"key"`
	Workspace     string          `json:"workspace,omitempty"`
	// Host, Placed, and Started mirror HostRequest. Checkpoints written
	// before worker hosts existed lack them and describe local work.
	Host     string   `json:"host,omitempty"`
	Placed   bool     `json:"placed,omitempty"`
	Started  bool     `json:"started,omitempty"`
	Retry    *Retry   `json:"retry,omitempty"`
	Error    string   `json:"error,omitempty"`
	Failover failover `json:"failover,omitzero"`
	// AgentMark is private to this file and the agent's environment. It is
	// absent from checkpoints written before the marker existed.
	AgentMark string `json:"agent_mark,omitempty"`
	// Stages is the progress of a multi-stage workflow by stage id.
	Stages map[string]stageRun `json:"stages,omitempty"`
	// BlockedSince is when recovery first found no durable continuation
	// for this claim. It is persisted so the orphan clock survives daemon
	// restarts.
	BlockedSince time.Time `json:"blocked_since,omitempty"`
}

func (l *Loop) checkpointPath(id string) string {
	return filepath.Join(l.CheckpointDir, SanitizeKey(id)+".json")
}

func (l *Loop) saveCheckpoint(s *session, phase checkpointPhase, retry *Retry) error {
	l.progress(s, string(phase), retry)
	return l.persistCheckpoint(s, phase, retry)
}

// persistCheckpoint writes the session's durable state without reporting progress.
func (l *Loop) persistCheckpoint(s *session, phase checkpointPhase, retry *Retry) error {
	if l.CheckpointDir == "" {
		return nil
	}
	return l.writeCheckpoint(sessionCheckpoint(s, phase, retry))
}

func sessionCheckpoint(s *session, phase checkpointPhase, retry *Retry) checkpoint {
	return checkpoint{Version: 1, Phase: phase, Issue: s.issue, Workflow: s.wf, Attempt: s.attempt, Turn: s.turn, Thread: s.thread, ThreadHarness: s.threadHarness, LastGate: s.lastGate, GateOutput: s.gateOutput, Key: s.key, Workspace: s.workspace, Host: s.host, Placed: s.placed, Started: s.started, Retry: retry, AgentMark: s.agentMark, Failover: s.failover, Stages: s.stages}
}

func (l *Loop) writeCheckpoint(saved checkpoint) error {
	if err := os.MkdirAll(l.CheckpointDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(l.CheckpointDir, ".checkpoint-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), l.checkpointPath(saved.Issue.ID)); err != nil {
		return err
	}
	dir, err := os.Open(l.CheckpointDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (l *Loop) readCheckpoint(path string) (checkpoint, error) {
	file, err := os.Open(path) // #nosec G304 -- caller selects a private checkpoint under the configured state root
	if err != nil {
		return checkpoint{}, err
	}
	defer func() { _ = file.Close() }()
	var saved checkpoint
	if err := json.NewDecoder(io.LimitReader(file, maxCheckpointBytes)).Decode(&saved); err != nil {
		return saved, err
	}
	validKey := saved.Key != "" && saved.Key == l.workspaceKey(saved.Issue)
	if saved.Version != 1 || saved.Issue.ID == "" || !validKey || saved.Workflow == nil || saved.Workflow.MaxTurns < 1 || saved.Attempt < 0 || saved.Turn < 0 {
		return saved, fmt.Errorf("invalid session checkpoint %s", path)
	}
	if saved.Retry != nil && (saved.Retry.IssueID != saved.Issue.ID || saved.Retry.Kind < RetryFailure || saved.Retry.Kind > RetryGate || saved.Retry.At.IsZero()) {
		return saved, fmt.Errorf("invalid checkpoint retry")
	}
	switch saved.Phase {
	case checkpointClaiming, checkpointPreparing, checkpointRunning, checkpointRetry, checkpointGate, checkpointDeferred, checkpointInterrupted, checkpointLegacy:
	default:
		return saved, fmt.Errorf("unknown checkpoint phase %q", saved.Phase)
	}
	if _, err := StageOrder(saved.Workflow.Stages); err != nil {
		return saved, fmt.Errorf("invalid checkpoint workflow: %w", err)
	}
	if filepath.Base(path) != SanitizeKey(saved.Issue.ID)+".json" {
		return saved, fmt.Errorf("checkpoint id does not match its filename")
	}
	if saved.Host != LocalHost {
		return saved, validRemotePlacement(saved)
	}
	expected, err := l.Spaces.dirFor(SanitizeKey(saved.Key))
	if err != nil {
		return saved, err
	}
	if saved.Workspace != "" && saved.Workspace != expected {
		return saved, fmt.Errorf("%w: %s saved workspace %q, configured workspace %q; restore the previous root or migrate the checkpoint and workspace before restarting", ErrWorkspaceRootChanged, path, saved.Workspace, expected)
	}
	return saved, nil
}

func checkpointSession(saved checkpoint) *session {
	s := &session{issue: saved.Issue, wf: saved.Workflow, attempt: saved.Attempt, turn: saved.Turn, thread: saved.Thread, threadHarness: saved.ThreadHarness, lastGate: saved.LastGate, gateOutput: saved.GateOutput, key: saved.Key, workspace: saved.Workspace, host: saved.Host, placed: saved.Placed, started: saved.Started, agentMark: saved.AgentMark, failover: saved.Failover, stages: saved.Stages}
	if !s.placed && s.workspace != "" {
		// Written before placement was recorded: the work is on this host,
		// and whether it was prompted is unknown.
		s.placed, s.started = true, true
	}
	return s
}

// resumePoint decides how a saved session re-enters the run path, whether its
// claim survived the restart or has to be taken again. An interrupted turn is
// replayed within its attempt, so it rewinds the session's turn counter.
func resumePoint(saved checkpoint, s *session) Retry {
	retry := Retry{IssueID: saved.Issue.ID, Kind: RetryContinuation, At: time.Now()}
	switch saved.Phase {
	case checkpointRunning, checkpointInterrupted:
		if s.turn > 0 {
			s.turn--
		}
		if s.attempt == 0 {
			retry.Kind = RetryFailure
		}
	case checkpointGate:
		retry.Kind = RetryGate
	default:
		if saved.Retry != nil {
			retry = *saved.Retry
		} else if s.attempt == 0 {
			retry.Kind = RetryFailure
		}
	}
	return retry
}

func (l *Loop) removeCheckpoint(id string) {
	if l.CheckpointDir == "" {
		return
	}
	if err := os.Remove(l.checkpointPath(id)); err != nil && !os.IsNotExist(err) {
		l.Log.Error("remove completed checkpoint", "issue", id, "error", err)
	}
}

// Restore loads this instance's private continuation state. Ownership is
// refreshed from the tracker before any process is stopped or work resumed.
// Transient failures remain pending for later ticks; healthy sessions still recover.
func (l *Loop) Restore(ctx context.Context, actor string) error {
	if l.CheckpointDir == "" {
		return nil
	}
	l.recoveryActor = actor
	entries, err := os.ReadDir(l.CheckpointDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		saved, err := l.readCheckpoint(filepath.Join(l.CheckpointDir, entry.Name()))
		if err != nil {
			failures = append(failures, err)
			continue
		}
		l.recovery[saved.Issue.ID] = saved
	}
	failure := errors.Join(failures...)
	if errors.Is(failure, ErrWorkspaceRootChanged) {
		return failure
	}
	l.recoveryScan = true
	l.recoverPending(ctx)
	return failure
}

func (l *Loop) discoverLegacy(ctx context.Context) error {
	if l.SymphonyProfile {
		l.recoveryScan = false
		return nil
	}
	issues, err := l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusInProgress}, Unlimited: true})
	if err != nil {
		return err
	}
	for _, issue := range issues {
		if issue.Assignee != l.recoveryActor || issue.Metadata[tracker.MetaKind] != "" {
			continue
		}
		// A previous pass may have yielded before this tick dispatched new work.
		if _, exists := l.recovery[issue.ID]; exists || l.sessions[issue.ID] != nil {
			continue
		}
		// Each checkpoint syncs both file and directory. Leave recoveryScan
		// set so the next tick can continue after the last durable claim.
		if err := ctx.Err(); err != nil {
			return err
		}
		// An older installation cannot safely reconstruct a missing conversation.
		saved := checkpoint{Version: 1, Phase: checkpointLegacy, Issue: issue, Workflow: l.Loader.Current(), Key: issue.ID, BlockedSince: time.Now()}
		l.recovery[issue.ID] = saved
		path := l.checkpointPath(issue.ID)
		if _, err := l.readCheckpoint(path); err != nil {
			if !os.IsNotExist(err) {
				// It may hold the only copy of the conversation.
				if err := os.Rename(path, path+unreadableSuffix); err != nil {
					return fmt.Errorf("set unusable checkpoint aside: %w", err)
				}
				l.Log.Warn("unusable checkpoint set aside", "issue", issue.ID, "path", path+unreadableSuffix, "error", err)
			}
			if err := l.writeCheckpoint(saved); err != nil {
				return err
			}
		}
	}
	l.recoveryScan = false
	return nil
}

// Recovery defaults. A pass is time-boxed so a slow tracker cannot hold up
// dispatch, and a blocked claim is re-inspected only occasionally.
const (
	defaultRecoveryBudget      = 15 * time.Second
	defaultRecoveryInspect     = 10 * time.Second
	defaultRecoveryConcurrency = 4
	defaultRecoveryRecheck     = 5 * time.Minute
)

// lookup is the prefetched tracker read for one pending recovery.
type lookup struct {
	issues []tracker.Issue
	err    error
}

// readIssues is the grouped lookup of a chunk of ids: one tracker read
// that includes closed issues, replacing an open read plus a closed read
// per id. An id absent from the answer no longer exists.
func (l *Loop) readIssues(ctx context.Context, ids []string) ([]tracker.Issue, error) {
	return l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{IDs: ids, IncludeClosed: true, Unlimited: true})
}

// recoveryChunk is how many ids one grouped recovery read carries.
const recoveryChunk = 25

// inspectAll reads the tracker state of every id in chunked grouped reads
// with bounded parallelism, each read time-boxed. On an embedded hub every
// bd call pays an engine start, so 80 claims cost a handful of calls instead
// of 80-160. Ids not reached before ctx ends are absent.
func (l *Loop) inspectAll(ctx context.Context, ids []string) map[string]lookup {
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()
	workers := l.RecoveryConcurrency
	if workers <= 0 {
		workers = defaultRecoveryConcurrency
	}
	box := l.RecoveryInspect
	if box <= 0 {
		box = defaultRecoveryInspect
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = make(map[string]lookup, len(ids))
		sem = make(chan struct{}, workers)
	)
	for start := 0; start < len(ids); start += recoveryChunk {
		chunk := ids[start:min(start+recoveryChunk, len(ids))]
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return out
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ictx, cancel := context.WithTimeout(ctx, box)
			defer cancel()
			issues, err := l.readIssues(ictx, chunk)
			byID := make(map[string][]tracker.Issue, len(chunk))
			for _, issue := range issues {
				byID[issue.ID] = append(byID[issue.ID], issue)
			}
			mu.Lock()
			for _, id := range chunk {
				out[id] = lookup{byID[id], err}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func (l *Loop) recoverPending(ctx context.Context) {
	ctx, cancel := l.controlContext(ctx)
	defer cancel()
	budget := l.RecoveryBudget
	if budget <= 0 {
		budget = defaultRecoveryBudget
	}
	ctx, cancelBudget := context.WithTimeout(ctx, budget)
	defer cancelBudget()
	if l.recoveryScan {
		if err := l.discoverLegacy(ctx); err != nil {
			l.Log.Warn("legacy claim inventory unavailable; retrying next tick", "error", err)
		}
	}
	l.recoveryDown = map[string]bool{}
	now := time.Now()
	var due []string
	for id, saved := range l.recovery {
		if saved.Phase == checkpointDeferred && saved.Retry != nil && saved.Retry.At.After(now) {
			continue
		}
		if l.sessions[id] != nil || now.Before(l.nextCheck[id]) {
			continue
		}
		due = append(due, id)
	}
	sort.Strings(due)
	looks := l.inspectAll(ctx, due)
	recheck := l.RecoveryRecheck
	if recheck <= 0 {
		recheck = defaultRecoveryRecheck
	}
	for _, id := range due {
		if ctx.Err() != nil {
			return
		}
		look, ok := looks[id]
		if !ok {
			continue
		}
		saved := l.recovery[id]
		resumed, err := l.resumeCheckpoint(ctx, saved, look)
		if err != nil {
			// Only a claim with no continuation state is parked; anything else
			// (a transient tracker error, a failed finalizer) retries next tick.
			// Paused work on an unreachable host is rechecked at a slower pace,
			// because each look costs a connection timeout.
			if errors.Is(err, ErrNoContinuation) || errors.Is(err, remote.ErrUnreachable) {
				l.nextCheck[id] = time.Now().Add(recheck)
			}
			l.noteBlocked(ctx, &saved, err)
			l.recovery[id] = saved
			continue
		}
		if resumed {
			delete(l.recovery, id)
			delete(l.nextCheck, id)
			delete(l.remoteStopped, id)
			l.Orphans.Delete(id)
		}
	}
}

// noteBlocked records why a claim cannot be recovered. A claim blocked for
// lack of continuation state is an orphan: its clock is persisted, and once
// it exceeds OrphanTTL (and no recorded agent can be alive) the daemon stops
// heartbeating it so the lease expires. The claim itself is never released.
func (l *Loop) noteBlocked(ctx context.Context, saved *checkpoint, err error) {
	id := saved.Issue.ID
	orphan := errors.Is(err, ErrNoContinuation)
	changed := saved.Error != err.Error()
	if orphan && saved.BlockedSince.IsZero() {
		saved.BlockedSince = time.Now()
		changed = true
	}
	saved.Error = err.Error()
	if changed {
		if werr := l.writeCheckpoint(*saved); werr != nil {
			l.Log.Warn("checkpoint write failed while recording blocked recovery", "issue", id, "error", werr)
		}
		l.Log.Error("session recovery blocked; preserving claim and workspace", "issue", id, "error", err)
	}
	if !orphan {
		return
	}
	claim := OrphanClaim{Issue: id, Owner: saved.Issue.Assignee, Since: saved.BlockedSince, Reason: saved.Error, Workspace: saved.Workspace}
	if dir, derr := l.Spaces.dirFor(SanitizeKey(saved.Key)); derr == nil {
		claim.Workspace = dir
		_, serr := os.Stat(dir)
		claim.WorkspacePresent = serr == nil
	}
	l.Orphans.Set(claim)
	if prev, _ := l.Orphans.Get(id); prev.Lapsed || l.OrphanTTL <= 0 || time.Since(saved.BlockedSince) < l.OrphanTTL {
		return
	}
	if gone, why := AgentGone(ctx, l.Tracker, id); !gone {
		l.Log.Warn("orphaned claim past ttl keeps heartbeating", "issue", id, "reason", why)
		return
	}
	l.Orphans.Lapse(id)
	l.Log.Warn("orphaned claim past ttl; heartbeats stopped, lease will expire (release it with `lambe claims release`)",
		"issue", id, "since", saved.BlockedSince, "ttl", l.OrphanTTL)
}

func (l *Loop) resumeCheckpoint(ctx context.Context, saved checkpoint, look lookup) (bool, error) {
	issues, err := look.issues, look.err
	if err != nil {
		return false, err
	}
	if len(issues) == 0 {
		// Only this checkpoint records every stage agent.
		if err := l.stopStageAgents(ctx, saved.Issue.ID, saved.AgentMark, saved.Stages); err != nil {
			return false, err
		}
		l.removeCheckpoint(saved.Issue.ID)
		return true, nil
	}
	issue := issues[0]
	disposition := l.issueDisposition(issue, true)
	if issue.Assignee != l.recoveryActor {
		// Relinquish foreign continuation state without touching its workspace or agent.
		if issue.Assignee != "" || disposition == issueTerminal {
			l.removeCheckpoint(issue.ID)
		}
		// Unclaimed ready work goes through the normal guarded claim path.
		return true, nil
	}
	if disposition == issueTerminal {
		if err := l.stopAgents(ctx, issue.ID, saved.AgentMark, saved.Stages); err != nil {
			return false, err
		}
		if saved.Phase == checkpointGate {
			if finalizer, ok := l.Gates.(CompletionFinalizer); ok {
				if err := finalizer.FinalizeCompletion(ctx, issue.ID); err != nil {
					return false, err
				}
			}
		}
		l.cleanup(ctx, checkpointSession(saved), "closed externally")
		l.removeCheckpoint(issue.ID)
		return true, nil
	}
	if disposition == issueInactive {
		if l.SymphonyProfile {
			if err := l.stopAgents(ctx, issue.ID, saved.AgentMark, saved.Stages); err != nil {
				return false, err
			}
			if !l.releaseSession(ctx, checkpointSession(saved), disposition.reason()) {
				return false, fmt.Errorf("could not release inactive issue %s", issue.ID)
			}
			return true, nil
		}
		// Paused work keeps its workspace and continuation; never reopen it.
		if err := l.stopAgents(ctx, issue.ID, saved.AgentMark, saved.Stages); err != nil {
			return false, err
		}
		if !l.remoteStopped[issue.ID] {
			if err := l.stopRecoveredAgent(ctx, checkpointSession(saved)); err != nil {
				return false, err
			}
			l.remoteStopped[issue.ID] = true
		}
		return false, nil
	}
	if saved.Phase == checkpointLegacy {
		return false, ErrNoContinuation
	}
	if issue.Status == tracker.StatusOpen {
		// A deferred turn whose time has passed: the tracker reopened the issue,
		// still assigned to us but no longer claimed. Dispatch claims it like any
		// other ready issue and resumes the saved attempt.
		return true, nil
	}
	if err := l.Tracker.Heartbeat(ctx, issue.ID); err != nil {
		return false, err
	}
	if err := l.stopAgents(ctx, issue.ID, saved.AgentMark, saved.Stages); err != nil {
		return false, err
	}
	if len(l.WorkflowRoutes) != 0 {
		_, pinnedRoute := l.workflowLoader(saved.Issue)
		currentWorkflow, currentRoute := l.workflowLoader(issue)
		if currentWorkflow == nil || currentRoute != pinnedRoute {
			return false, fmt.Errorf("task route %q differs from pinned attempt route %q", currentRoute, pinnedRoute)
		}
	}
	s := checkpointSession(saved)
	s.issue = issue
	// The worker repeats this, and insists on it, before touching the
	// workspace, so an unreachable host does not hold up recovery.
	if err := l.stopRecoveredAgent(ctx, s); err != nil {
		l.Log.Warn("recovered agent not confirmed stopped; its run waits for the host", "issue", issue.ID, "host", s.host, "error", err)
	}
	retry := resumePoint(saved, s)
	if err := l.saveCheckpoint(s, checkpointRetry, &retry); err != nil {
		return false, err
	}
	l.sessions[issue.ID] = s
	l.retries.Add(retry)
	l.Log.Info("session recovered", "issue", issue.ID, "attempt", s.attempt, "turn", s.turn, "thread", s.thread, "host", hostName(s.host))
	return true, nil
}

// stopRecordedAgent stops the newest recorded agent of a session that has no
// saved marker.
func (l *Loop) stopRecordedAgent(ctx context.Context, id string) error {
	return l.stopMarkedAgent(ctx, id, "")
}

// stopAgents stops the newest recorded agent of a session and every agent its
// stages recorded.
func (l *Loop) stopAgents(ctx context.Context, id, mark string, stages map[string]stageRun) error {
	if err := l.stopMarkedAgent(ctx, id, mark); err != nil {
		return err
	}
	return l.stopStageAgents(ctx, id, mark, stages)
}

func (l *Loop) stopStageAgents(ctx context.Context, id, mark string, stages map[string]stageRun) error {
	for _, stage := range slices.Sorted(maps.Keys(stages)) {
		if err := l.stopAgentGroup(ctx, id, stages[stage].PGID, stages[stage].ProcessIdentity, mark); err != nil {
			return fmt.Errorf("stage %q: %w", stage, err)
		}
	}
	return nil
}

// stopMarkedAgent stops the newest recorded agent of a session.
func (l *Loop) stopMarkedAgent(ctx context.Context, id, mark string) error {
	attempts, err := l.Tracker.Attempts(ctx, id)
	if err != nil {
		return err
	}
	var latest tracker.Attempt
	for _, attempt := range attempts {
		if attempt.Number > latest.Number {
			latest = attempt
		}
	}
	return l.stopAgentGroup(ctx, id, latest.PGID, latest.ProcessIdentity, mark)
}

// stopAgentGroup stops one recorded process group; zero means none. The
// recorded leader's kernel identity proves that the group is ours. Once the
// leader has exited, only the marker in each remaining member's own
// environment does.
func (l *Loop) stopAgentGroup(ctx context.Context, id string, pgid int, recorded, mark string) error {
	if pgid == 0 {
		return nil
	}
	if pgid <= 1 {
		return fmt.Errorf("invalid recorded process group %d", pgid)
	}
	err := proc.Kill(pgid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	identity, identityErr := proc.ProcessIdentity(pgid)
	if identityErr == nil && recorded != "" && identity != recorded {
		// A different boot/process incarnation proves the recorded local agent is gone.
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot verify recorded process group: %w", err)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if errors.Is(identityErr, os.ErrNotExist) && mark != "" {
		if err := proc.TerminateMarkedGroup(stopCtx, pgid, recorded, mark, time.Second); err != nil {
			return fmt.Errorf("leader of recorded process group %d is gone: %w", pgid, err)
		}
		l.Log.Info("stopped agent processes that outlived their leader", "issue", id, "pgid", pgid)
		return nil
	}
	if identityErr != nil || recorded == "" {
		return fmt.Errorf("recorded process identity cannot be verified for group %d", pgid)
	}
	return proc.TerminateGroup(stopCtx, pgid, time.Second)
}
