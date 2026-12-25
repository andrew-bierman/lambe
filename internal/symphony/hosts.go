package symphony

import (
	"context"
	"errors"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// LocalHost is the host name of runs on the daemon's own machine.
const LocalHost = ""

var (
	// ErrNoHost reports that no eligible host can take the run now, because
	// every match is offline, overloaded, or full. The run should wait.
	ErrNoHost = errors.New("no eligible host available")
	// ErrHostOffline reports that the host holding a run's started work is
	// unreachable but not yet given up on. The run should wait for it.
	ErrHostOffline = errors.New("worker host offline")
)

// HostRequest asks for somewhere to run one issue.
type HostRequest struct {
	// Issue supplies the routing labels.
	Issue tracker.Issue
	// Placed reports that Previous, possibly LocalHost, holds the issue's
	// workspace from an earlier run.
	Placed bool
	// Previous is the host that last held the issue.
	Previous string
	// Started reports that an agent was already prompted on Previous, so
	// moving elsewhere abandons side effects and must be a new attempt.
	Started bool
}

// HostPool chooses hosts for runs and tracks their health and load.
// Implementations are safe for concurrent use, and no method except those of
// the returned Workspaces performs network I/O.
type HostPool interface {
	// Reserve holds a slot for the issue until Release and returns its host.
	// A repeated call returns the existing reservation. It prefers Previous,
	// and fails with ErrNoHost or ErrHostOffline.
	Reserve(req HostRequest) (string, error)
	// Release frees the issue's slot; it is a no-op without a reservation.
	Release(issueID string)
	// ReportUnreachable marks a host offline ahead of its next health check.
	ReportUnreachable(host string, cause error)
	// Workspaces returns the workspace operations of a remote host. It
	// fails for a host that is no longer configured.
	Workspaces(host string) (Workspaces, error)
}

// Workspaces manages one host's per-issue workspaces. Errors wrap
// remote.ErrUnreachable when the host could not be contacted.
type Workspaces interface {
	// Ensure returns the workspace for key, creating it when absent; see
	// WorkspaceManager.Ensure.
	Ensure(ctx context.Context, key string, hooks map[HookName]string) (*Workspace, error)
	// Remove runs before_remove and deletes the workspace.
	Remove(ctx context.Context, key string, hooks map[HookName]string) error
	// RunBeforeRun runs the before_run hook; failure aborts the attempt.
	RunBeforeRun(ctx context.Context, dir string, hooks map[HookName]string) error
	// RunAfterRun runs the after_run hook; failures are logged and ignored.
	RunAfterRun(ctx context.Context, dir string, hooks map[HookName]string)
	// StopAgent ends any agent still running for key and returns once it is
	// gone. It is a no-op when none is recorded.
	StopAgent(ctx context.Context, key string) error
}
