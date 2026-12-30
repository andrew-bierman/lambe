package symphony

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ErrRunActive reports an issue whose worker has not stopped yet.
var ErrRunActive = errors.New("run is still active")

// Running reports whether a worker for the issue is still at work. Like Tick,
// it must not run concurrently with another coordinator operation.
func (l *Loop) Running(id string) bool {
	w := l.active[id]
	if w == nil {
		return false
	}
	select {
	case <-w.done:
		return false
	default:
		return true
	}
}

// Rearm prepares an issue an operator returned to the open pool: it forgets
// the schedule held for it and saves a continuation that starts the same
// attempt at the next dispatch. Like Tick, it must not run concurrently with
// another coordinator operation.
func (l *Loop) Rearm(ctx context.Context, issue tracker.Issue) error {
	id := issue.ID
	if l.Running(id) {
		return ErrRunActive
	}
	l.collect(ctx)
	var saved checkpoint
	have := false
	if s := l.sessions[id]; s != nil {
		l.closeRunnerSession(ctx, id)
		saved, have = sessionCheckpoint(s, checkpointRetry, nil), true
		delete(l.sessions, id)
	} else if pending, ok := l.recovery[id]; ok && pending.Phase != checkpointLegacy {
		saved, have = pending, true
	} else if l.CheckpointDir != "" {
		if read, err := l.readCheckpoint(l.checkpointPath(id)); err == nil && read.Phase != checkpointLegacy {
			saved, have = read, true
		}
	}
	delete(l.recovery, id)
	delete(l.nextCheck, id)
	delete(l.remoteStopped, id)
	l.Orphans.Delete(id)
	l.retries.Remove(id)
	if l.CheckpointDir == "" {
		return nil
	}
	if !have {
		// A stopped run gave up its checkpoint; its attempt number survives
		// in the tracker.
		attempts, err := l.Tracker.Attempts(ctx, id)
		if err != nil {
			return fmt.Errorf("read attempts of %s: %w", id, err)
		}
		latest := 0
		for _, a := range attempts {
			latest = max(latest, a.Number)
		}
		loader, label := l.workflowLoader(issue)
		if latest == 0 || loader == nil {
			l.removeCheckpoint(id)
			return nil
		}
		// A claim takes a restored workflow as already prepared, so prepare it
		// here: without this the run loses its workflow's gates and settings.
		wf := loader.Current()
		if l.PrepareWorkflow != nil {
			prepared, err := l.PrepareWorkflow(label, *wf)
			if err != nil {
				return fmt.Errorf("prepare the workflow of %s: %w", id, err)
			}
			wf = &prepared
		}
		saved = checkpoint{Version: 1, Issue: issue, Workflow: wf, Key: l.workspaceKey(issue), Attempt: latest}
	}
	retry := Retry{IssueID: id, Kind: RetryContinuation, At: time.Now()}
	if saved.Attempt == 0 {
		retry.Kind = RetryFailure
	}
	saved.Phase, saved.Retry, saved.Turn, saved.Stages = checkpointRetry, &retry, 0, nil
	saved.Error, saved.BlockedSince = "", time.Time{}
	return l.writeCheckpoint(saved)
}
