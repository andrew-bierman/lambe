package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// Sentinel errors for typed run-control outcomes across MCP, HTTP, and CLI.
var (
	// ErrUnknownRun reports a handle not present in the run registry.
	ErrUnknownRun = errors.New("unknown run")
	// ErrRunControlRefused reports a valid handle whose spawn or cancel was
	// refused by policy or ownership (closed issue, loop-owned run, missing PGID).
	ErrRunControlRefused = errors.New("run control refused")
)

// cancelGrace bounds the kill ladder a Control cancel may run against a
// live run's process group.
const cancelGrace = 10 * time.Second

// ControlAdapter implements mcp.Control over daemon state: the live run
// registry plus the primary tracker for spawn registration. It is a thin
// adapter — SpawnRun only registers, it never waits on run progress — and
// holds no state of its own beyond the seams it reads.
type ControlAdapter struct {
	// Registry is the daemon's live run state.
	Registry *RunRegistry
	// Tracker is the primary tracker; spawns ensure their issue exists.
	Tracker tracker.Tracker
	// MaxDepth is the highest supervision depth a spawned run may run at;
	// zero or negative means mcp.DefaultMaxDepth.
	MaxDepth int
	// Log receives cancel outcomes; nil uses the default logger.
	Log *slog.Logger
}

// Compile-time check that ControlAdapter satisfies the MCP control seam.
var _ mcp.Control = (*ControlAdapter)(nil)

// SpawnRun registers a new supervised run: an existing issue is used as it is,
// any other spec.IssueID is ensured in the tracker as a creation key
// (idempotent), and a pending run is recorded with the id of the tracker's
// issue as its handle. The next tick dispatches it. It returns immediately.
//
// Depth authority lives here, not in the client: spec.Depth is the calling
// context's depth, and the run's effective depth is derived as spec.Depth+1
// against the configured maximum — a spawn requested from a context at or
// over the maximum is refused with an *mcp.DepthError rather than
// registered. The derived depth is recorded on the registered Run (run.Depth)
// and is the value the harness env assembly must export to the child as
// mcp.DepthEnvVar (LAMBE_DEPTH); the client-supplied value is never used
// as the run's depth.
func (a *ControlAdapter) SpawnRun(ctx context.Context, spec mcp.RunSpec) (mcp.RunHandle, error) {
	if a.Registry == nil || a.Tracker == nil {
		return mcp.RunHandle{}, errors.New("daemon control: registry and tracker are required")
	}
	if spec.IssueID == "" {
		return mcp.RunHandle{}, errors.New("daemon control: issue id is required")
	}
	maxDepth := a.MaxDepth
	if maxDepth < 1 {
		maxDepth = mcp.DefaultMaxDepth
	}
	runDepth := spec.Depth + 1
	if runDepth > maxDepth {
		return mcp.RunHandle{}, &mcp.DepthError{CallerDepth: spec.Depth, MaxDepth: maxDepth}
	}
	title := spec.Prompt
	if title == "" {
		title = "lambe run " + spec.IssueID
	}
	// Ordinary reads omit closed issues, which must not look missing here.
	found, err := a.Tracker.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{spec.IssueID}, IncludeClosed: true})
	if err != nil {
		return mcp.RunHandle{}, fmt.Errorf("look up issue %s: %w", spec.IssueID, err)
	}
	var issue tracker.Issue
	if i := slices.IndexFunc(found, func(i tracker.Issue) bool { return i.ID == spec.IssueID }); i >= 0 {
		issue = found[i]
	} else {
		// The tracker derives the issue's id from the key, usually by adding
		// its prefix.
		issue, err = a.Tracker.EnsureIssue(ctx, spec.IssueID, tracker.IssueSpec{
			Title:    firstLine(title),
			Priority: 2,
			Metadata: map[string]string{"lambe_spawn_depth": fmt.Sprintf("%d", runDepth)},
		})
		if err != nil {
			return mcp.RunHandle{}, fmt.Errorf("ensure issue %s: %w", spec.IssueID, err)
		}
	}
	if issue.Status == tracker.StatusClosed {
		return mcp.RunHandle{}, fmt.Errorf("%w: issue %s is closed; reopen it before starting a run", ErrRunControlRefused, issue.ID)
	}
	a.Registry.Register(issue.ID, "issues", spec.Prompt, spec.Workspace, runDepth)
	return mcp.NewRunHandle(issue.ID), nil
}

// RunStatus returns the run's current typed snapshot.
func (a *ControlAdapter) RunStatus(_ context.Context, handle mcp.RunHandle) (mcp.RunStatus, error) {
	run, ok := a.Registry.Lookup(handle.String())
	if !ok {
		return mcp.RunStatus{}, fmt.Errorf("%w %q", ErrUnknownRun, handle.String())
	}
	return mcp.RunStatus{
		IssueID:     run.IssueID,
		State:       run.State,
		Attempt:     run.Attempt,
		LastEventAt: run.LastEventAt,
		WakeAt:      run.WakeAt,
		Outcome:     run.Outcome,
	}, nil
}

// RunOutput returns the run's artifact paths and bounded tail. The daemon
// does not yet own transcript artifacts (that lands with the harness
// wiring), so artifacts are empty and the tail is the registry's bounded
// record of recent output.
func (a *ControlAdapter) RunOutput(_ context.Context, handle mcp.RunHandle) (mcp.RunOutput, error) {
	run, ok := a.Registry.Lookup(handle.String())
	if !ok {
		return mcp.RunOutput{}, fmt.Errorf("%w %q", ErrUnknownRun, handle.String())
	}
	return mcp.RunOutput{Tail: run.Tail}, nil
}

// CancelRun stops a live run's recorded process group with the bounded kill
// ladder and marks the run canceled. A run it cannot stop is an error and
// keeps its state.
func (a *ControlAdapter) CancelRun(_ context.Context, handle mcp.RunHandle) (mcp.CancelResult, error) {
	run, ok := a.Registry.Lookup(handle.String())
	if !ok {
		return mcp.CancelResult{}, fmt.Errorf("%w %q", ErrUnknownRun, handle.String())
	}
	if !runLive(run.State) {
		return mcp.CancelResult{State: run.State, Outcome: run.Outcome}, nil
	}
	if run.PGID <= 0 && !run.ProjectionOnly {
		return mcp.CancelResult{}, fmt.Errorf("%w: run %q was not canceled: no agent process is recorded here, and a daemon can still run its issue; change its tracker state to stop it", ErrRunControlRefused, handle.String())
	}
	if run.ProjectionOnly {
		return mcp.CancelResult{}, fmt.Errorf("%w: run %q is owned by the supervisor; change its tracker state to stop it", ErrRunControlRefused, handle.String())
	}
	if err := a.Registry.TerminateGroup(handle.String(), cancelGrace); err != nil {
		log := a.Log
		if log == nil {
			log = slog.Default()
		}
		log.Warn("cancel: group termination reported an error", "run", handle.String(), "error", err)
		return mcp.CancelResult{}, fmt.Errorf("run %q was not canceled: %w", handle.String(), err)
	}
	a.Registry.MarkCanceled(handle.String())
	return mcp.CancelResult{State: mcp.StateCanceled, Outcome: "canceled by caller"}, nil
}

// ListRuns returns a snapshot of all runs in registration order.
func (a *ControlAdapter) ListRuns(context.Context) ([]mcp.RunInfo, error) {
	runs := a.Registry.List()
	out := make([]mcp.RunInfo, 0, len(runs))
	for _, run := range runs {
		out = append(out, mcp.RunInfo{
			Handle:  mcp.NewRunHandle(run.IssueID),
			IssueID: run.IssueID,
			Status: mcp.RunStatus{
				State:       run.State,
				Attempt:     run.Attempt,
				LastEventAt: run.LastEventAt,
				WakeAt:      run.WakeAt,
				Outcome:     run.Outcome,
			},
		})
	}
	return out, nil
}

// firstLine reduces a prompt to its first line for an issue title.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	if len(line) <= maxTitleBytes {
		return line
	}
	return strings.ToValidUTF8(line[:maxTitleBytes-len("…")], "") + "…"
}

// maxTitleBytes is the longest issue title bd accepts.
const maxTitleBytes = 500
