package symphony

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

type workerStop int

const (
	workerRunning workerStop = iota
	workerTerminal
	workerInactive
	workerMissing
	workerClaimLost
)

// A worker owns its session copy until done closes. Only the coordinator
// changes active, sessions, the retry queue, or stop; it reads results after done.
type worker struct {
	loop        *Loop
	host        string // reserved by the coordinator for this run
	session     *session
	cancel      context.CancelFunc
	done        chan struct{}
	retry       *Retry
	finished    bool
	stop        workerStop
	refreshStop issueDisposition
	state       string
	interrupted bool
	settling    atomic.Bool
	// stageGates counts stage gate evaluations in progress. Unlike settling,
	// they end while the worker goes on.
	stageGates atomic.Int32
}

// settlingNow reports that the worker is in a tracker transition of its own,
// which must not be canceled half-way.
func (w *worker) settlingNow() bool { return w.settling.Load() || w.stageGates.Load() > 0 }

func (l *Loop) capacity() int { return l.Loader.Current().MaxConcurrentAgents }

func issueState(issue tracker.Issue) string {
	if state := normalizeState(string(issue.State)); state != "" {
		return state
	}
	return normalizeState(string(issue.Status))
}

func (l *Loop) hasStateSlot(wf *Workflow, state string) bool {
	if wf == nil || wf.MaxConcurrentAgentsByState[state] == 0 {
		return true
	}
	limit := wf.MaxConcurrentAgentsByState[state]
	for _, worker := range l.active {
		if worker.state == state {
			limit--
			if limit == 0 {
				return false
			}
		}
	}
	return true
}

// start runs the session on host, whose slot the caller has reserved; collect
// releases it. With a Budget, the caller has also taken the slot the worker
// returns on exit.
func (l *Loop) start(ctx context.Context, s *session, kind RetryKind, host string) {
	ctx = tracker.WithoutReadSnapshot(ctx)
	if l.SymphonyProfile && kind == RetryGate {
		// A resumed Lambe checkpoint can retain its old gate retry.
		kind = RetryFailure
	}
	workerCtx, cancel := context.WithCancel(ctx)
	copySession := *s
	w := &worker{loop: l, host: host, session: &copySession, cancel: cancel, done: make(chan struct{}), state: issueState(s.issue)}
	l.active[s.issue.ID] = w
	go func() {
		defer func() {
			if l.Budget != nil {
				if w.retry != nil && w.retry.Kind == RetryFailure {
					// The agent would otherwise idle through the backoff,
					// outside the budget; the next attempt restarts it anyway.
					l.closeRunnerSession(workerCtx, s.issue.ID)
					w.session.agentLive = false
				}
				defer l.Budget.Release()
			}
			close(w.done)
			if l.SymphonyProfile {
				select {
				case l.wakeups <- struct{}{}:
				default:
				}
			}
		}()
		w.run(workerCtx, ctx, kind, logging.WithIssue(l.Log, s.issue.ID))
		if workerCtx.Err() != nil {
			l.closeRunnerSession(workerCtx, s.issue.ID)
			w.session.agentLive = false
			if !w.finished {
				limit := remoteStopTimeout
				if ctx.Err() != nil {
					limit = remoteShutdownStop
				}
				l.releaseRemoteAgent(context.WithoutCancel(ctx), w.session, limit)
			}
		}
	}()
}

func (w *worker) terminal(ctx context.Context, s *session, reason string) {
	w.loop.cleanup(ctx, s, reason)
	w.loop.removeCheckpoint(s.issue.ID)
	w.finished = true
}

func (l *Loop) collect(ctx context.Context) {
	for id, w := range l.active {
		select {
		case <-w.done:
			w.cancel()
			delete(l.active, id)
			l.releaseHost(id)
			switch w.stop {
			case workerRunning:
			case workerClaimLost:
				// The worker may have returned before it was canceled, leaving
				// its agent alive for a next turn that will not come.
				l.closeRunnerSession(ctx, id)
				if w.session.agentLive {
					// The claim was lost after the worker finished, between turns.
					l.releaseRemoteAgent(ctx, w.session, remoteStopTimeout)
				}
				if !w.finished {
					// A finished worker gave the claim up itself; a deferral
					// must keep its saved continuation and reported phase.
					l.progress(w.session, phaseClaimLost, nil)
					l.removeCheckpoint(id)
				}
				delete(l.sessions, id)
				continue
			case workerTerminal:
				w.refreshStop = issueTerminal
			case workerInactive:
				w.refreshStop = issueInactive
			case workerMissing:
				w.refreshStop = issueMissing
			}
			switch {
			case w.finished:
				delete(l.sessions, id)
			case w.refreshStop == issueTerminal:
				l.terminal(ctx, w.session, w.refreshStop.reason())
			case w.refreshStop != issueActive:
				if l.releaseSession(ctx, w.session, w.refreshStop.reason()) {
					delete(l.sessions, id)
				} else {
					l.sessions[id] = w.session
					l.retries.Add(Retry{IssueID: id, Kind: RetryContinuation, At: time.Now().Add(l.ContinuationDelay)})
				}
			default:
				l.sessions[id] = w.session
				if w.retry != nil {
					l.retries.Add(*w.retry)
				}
			}
		default:
		}
	}
}

func (l *Loop) reconcileWorkers(ctx context.Context) {
	ids := make([]string, 0, len(l.active))
	for id, w := range l.active {
		if w.stop == workerRunning {
			ids = append(ids, id)
		} else if !w.settlingNow() {
			// It was spared for a stage gate that has finished since.
			w.cancel()
		}
	}
	present, err := refreshIssueStates(ctx, l.Tracker, ids)
	if err != nil {
		l.Log.Warn("active reconciliation unavailable; keeping workers", "error", err)
		return
	}
	for _, id := range ids {
		w := l.active[id]
		issue, found := present[id]
		switch l.issueDisposition(issue, found) {
		case issueActive:
			w.state = issueState(issue)
			continue
		case issueTerminal:
			w.stop = workerTerminal
		case issueInactive:
			w.stop = workerInactive
		case issueMissing:
			w.stop = workerMissing
		}
		if !w.settlingNow() {
			w.cancel()
		}
	}
	for _, id := range ids {
		w := l.active[id]
		if w.stop != workerRunning {
			continue
		}
		if err := l.Tracker.Heartbeat(ctx, id); errors.Is(err, tracker.ErrNotOwner) {
			// A worker can close or defer its own issue after reconciliation but before heartbeat.
			if w.settlingNow() {
				issues, readErr := l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{id}, IncludeClosed: true})
				if readErr != nil {
					l.Log.Warn("settling ownership recheck unavailable; keeping worker", "issue", id, "error", readErr)
					continue
				}
				if len(issues) == 1 && issues[0].Status == tracker.StatusClosed {
					w.stop = workerTerminal
					continue
				}
				if len(issues) == 1 && issues[0].Status == tracker.StatusDeferred {
					w.stop = workerInactive
					continue
				}
			}
			w.stop = workerClaimLost
			w.cancel()
			l.issueLog(present[id]).Info("active claim lost; stopping worker")
		} else if err != nil {
			l.issueLog(present[id]).Warn("active ownership check unavailable; keeping worker", "error", err)
		}
	}
}

// Wait joins workers already launched by Tick and collects their results.
// Like Tick, it must not run concurrently with another coordinator operation.
// It does not dispatch retries or new work.
func (l *Loop) Wait(ctx context.Context) error {
	for _, w := range l.active {
		select {
		case <-w.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	l.collect(ctx)
	return nil
}

// Close cancels and joins all active workers and closes retained runner sessions.
// It leaves tracker claims and workspaces intact for restart recovery.
func (l *Loop) Close(ctx context.Context) error {
	for _, w := range l.active {
		w.cancel()
	}
	if err := l.Wait(ctx); err != nil {
		return err
	}
	for id := range l.sessions {
		l.closeRunnerSession(ctx, id)
	}
	return nil
}
