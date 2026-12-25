package symphony

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// remoteStopTimeout bounds stopping one agent on a worker host.
const remoteStopTimeout = 30 * time.Second

// remoteShutdownStop bounds the same during daemon shutdown, which has its
// own overall bound; recovery stops whatever this misses.
const remoteShutdownStop = 3 * time.Second

// remoteShutdownCleanup is how long removing a finished run's workspace may
// continue after shutdown begins.
const remoteShutdownCleanup = 10 * time.Second

// HookTimeoutSetter is the optional Workspaces seam for a workflow's own hook
// timeout, which otherwise applies only to local workspaces.
type HookTimeoutSetter interface {
	// WithHookTimeout returns the same workspaces with another hook timeout.
	WithHookTimeout(timeout time.Duration) Workspaces
}

// localWorkspaces adapts the daemon's own WorkspaceManager to Workspaces.
type localWorkspaces struct{ *WorkspaceManager }

// StopAgent is a no-op: local agents are stopped by the process group
// recorded with their tracker attempt, see Loop.stopRecordedAgent.
func (localWorkspaces) StopAgent(context.Context, string) error { return nil }

// Ensure first stops a hook that a killed daemon left running for key.
func (w localWorkspaces) Ensure(ctx context.Context, key string, hooks map[HookName]string) (*Workspace, error) {
	if err := w.stopStaleHook(ctx, key); err != nil {
		return nil, err
	}
	return w.WorkspaceManager.Ensure(ctx, key, hooks)
}

// Remove first stops a hook that a killed daemon left running for key.
func (w localWorkspaces) Remove(ctx context.Context, key string, hooks map[HookName]string) error {
	if err := w.stopStaleHook(ctx, key); err != nil {
		return err
	}
	return w.WorkspaceManager.Remove(ctx, key, hooks)
}

// pool returns the host pool, or nil when every run is local.
func (l *Loop) pool() HostPool {
	if l.SymphonyProfile {
		return nil
	}
	return l.Hosts
}

// reserve holds a slot for the session, routed by the labels on issue.
func (l *Loop) reserve(s *session, issue tracker.Issue) (string, error) {
	pool := l.pool()
	if pool == nil {
		return LocalHost, nil
	}
	s.routing = issue
	return pool.Reserve(HostRequest{Issue: issue, Placed: s.placed, Previous: s.host, Started: s.started})
}

func (l *Loop) releaseHost(id string) {
	if pool := l.pool(); pool != nil {
		pool.Release(id)
	}
}

// spacesFor returns the workspace operations of the session's host.
func (l *Loop) spacesFor(s *session) (Workspaces, error) {
	if s.host == LocalHost {
		spaces := l.workspaceManager(s.wf, l.issueLog(s.issue))
		return localWorkspaces{&spaces}, nil
	}
	pool := l.pool()
	if pool == nil {
		return nil, fmt.Errorf("worker host %q is not configured", s.host)
	}
	spaces, err := pool.Workspaces(s.host)
	if tunable, ok := spaces.(HookTimeoutSetter); ok && err == nil && s.wf.HookTimeout > 0 {
		spaces = tunable.WithHookTimeout(s.wf.HookTimeout)
	}
	return spaces, err
}

// hostLost reports whether err means the session's worker host could not be
// contacted, and if so tells the pool. An error from an ended context is not
// evidence about the host.
func (l *Loop) hostLost(ctx context.Context, s *session, err error) bool {
	if s.host == LocalHost || ctx.Err() != nil || !errors.Is(err, remote.ErrUnreachable) {
		return false
	}
	if pool := l.pool(); pool != nil {
		pool.ReportUnreachable(s.host, err)
	}
	return true
}

// boundRemote limits one remote operation, leaving at least half of any
// remaining deadline for the tracker writes that follow it.
func boundRemote(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, limit)
}

// outlive returns a context that ends grace after ctx does.
func outlive(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	longer, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-longer.Done():
		}
	})
	return longer, func() {
		stop()
		cancel()
	}
}

// stopRemoteAgent ends any agent left on the session's worker host. It is a
// no-op for local sessions.
func (l *Loop) stopRemoteAgent(ctx context.Context, s *session, limit time.Duration) error {
	if s.host == LocalHost {
		return nil
	}
	spaces, err := l.spacesFor(s)
	if err != nil {
		return err
	}
	stopCtx, cancel := boundRemote(ctx, limit)
	defer cancel()
	err = spaces.StopAgent(stopCtx, s.key)
	if err == nil {
		return nil
	}
	l.hostLost(ctx, s, err)
	if stopCtx.Err() != nil && ctx.Err() == nil {
		// A host that accepts connections but never answers is as good as gone.
		return fmt.Errorf("stop agent on %s: %w: no answer in time: %w", s.host, remote.ErrUnreachable, err)
	}
	return fmt.Errorf("stop agent on %s: %w", s.host, err)
}

// stopRecoveredAgent is stopRemoteAgent for a recovery pass.
func (l *Loop) stopRecoveredAgent(ctx context.Context, s *session) error {
	if l.recoveryDown[s.host] {
		return fmt.Errorf("stop agent on %s: %w", s.host, remote.ErrUnreachable)
	}
	err := l.stopRemoteAgent(ctx, s, remoteStopTimeout)
	if errors.Is(err, remote.ErrUnreachable) {
		l.recoveryDown[s.host] = true
	}
	return err
}

// releaseRemoteAgent is stopRemoteAgent for paths that give the issue up and
// must not be held back by the host.
func (l *Loop) releaseRemoteAgent(ctx context.Context, s *session, limit time.Duration) {
	if err := l.stopRemoteAgent(ctx, s, limit); err != nil {
		l.Log.Warn("agent may still be running on worker host",
			"issue", s.issue.ID, "host", s.host, "workspace", s.workspace, "error", err)
	}
}

// removeWorkspace deletes the session's workspace after its run ended. A
// worker host that cannot be cleaned is logged and left behind.
func (l *Loop) removeWorkspace(ctx context.Context, s *session, log *slog.Logger) {
	spaces, err := l.spacesFor(s)
	if err == nil {
		err = l.stopRemoteAgent(ctx, s, remoteStopTimeout)
	}
	if err == nil {
		removeCtx := ctx
		if s.host != LocalHost {
			manager := l.workspaceManager(s.wf, log)
			var cancel context.CancelFunc
			removeCtx, cancel = boundRemote(ctx, manager.hookTimeout()+remoteStopTimeout)
			defer cancel()
		}
		err = spaces.Remove(removeCtx, s.key, s.wf.Hooks)
		l.hostLost(ctx, s, err)
	}
	switch {
	case err == nil:
	case s.host == LocalHost:
		log.Error("terminal workspace cleanup failed", "error", err)
	default:
		log.Error("workspace left behind on worker host", "host", s.host, "workspace", s.workspace, "error", err)
	}
}

// run enters the retry path for kind on the host the coordinator reserved.
func (w *worker) run(ctx, daemonCtx context.Context, kind RetryKind, log *slog.Logger) {
	l, s := w.loop, w.session
	if s.placed && s.host != w.host {
		started := s.started
		if err := w.leaveHost(ctx, s, w.host, log); err != nil {
			log.Error("previous host not safely stopped; not moving", "host", hostName(s.host), "error", err)
			w.schedule(s, kind, l.failureDelay(s))
			return
		}
		switch {
		case started:
			kind = RetryFailure
		case kind == RetryGate:
			kind = RetryContinuation
		}
	}
	s.host = w.host
	if kind != RetryGate {
		w.runAttempt(ctx, daemonCtx, s, kind == RetryFailure)
		return
	}
	if s.host != LocalHost && !s.agentLive {
		// A restarted daemon must not judge a workspace an old agent can still change.
		if err := l.stopRemoteAgent(ctx, s, remoteStopTimeout); err != nil {
			log.Warn("gate held: worker host not ready", "host", s.host, "error", err)
			w.schedule(s, RetryGate, l.ContinuationDelay)
			return
		}
		s.agentLive = true
	}
	w.evaluateGate(ctx, s, s.gateOutput, log)
}

// leaveHost gives up the session's placement in favor of host `to`. Started
// work loses its conversation and settled output, which live on the old
// host, but keeps the last gate verdict to explain the new attempt. A
// reachable old host must confirm its agent is stopped; one that cannot be
// contacted or is no longer configured is left behind.
func (w *worker) leaveHost(ctx context.Context, s *session, to string, log *slog.Logger) error {
	l := w.loop
	l.closeRunnerSession(ctx, s.issue.ID)
	s.agentLive = false
	// This also covers the local client of a remote agent.
	if err := l.stopAgents(ctx, s.issue.ID, "", s.stages); err != nil {
		return err
	}
	if _, err := l.spacesFor(s); err != nil {
		log.Warn("previous worker host unavailable; its workspace is left behind", "host", s.host, "error", err)
	} else if err := l.stopRemoteAgent(ctx, s, remoteStopTimeout); errors.Is(err, remote.ErrUnreachable) {
		log.Warn("previous worker host unreachable; its agent and workspace are left behind",
			"host", s.host, "workspace", s.workspace, "error", err)
	} else if err != nil {
		return err
	}
	log.Warn("run moved to another host", "from", hostName(s.host), "to", hostName(to),
		"left_workspace", s.workspace, "started", s.started, "attempt", s.attempt)
	if s.started {
		s.turn, s.gateErrors = 0, 0
		s.thread, s.threadHarness, s.gateOutput = "", "", ""
		s.stages = nil // their files are on the old host
	}
	s.host, s.workspace, s.started = to, "", false
	return nil
}

// failOver moves a run that was never prompted off its unreachable host and
// reports whether another host took it.
func (w *worker) failOver(s *session, log *slog.Logger) bool {
	l := w.loop
	l.releaseHost(s.issue.ID)
	if s.started {
		return false
	}
	host, err := l.reserve(s, s.routing)
	if err != nil {
		log.Info("no other host can take the run; waiting", "host", hostName(s.host), "error", err)
		return false
	}
	if host == s.host {
		// It answered a health check meanwhile. Retry on a later tick
		// rather than spin on a flapping host.
		l.releaseHost(s.issue.ID)
		return false
	}
	log.Warn("run moved to another host", "from", hostName(s.host), "to", hostName(host),
		"left_workspace", s.workspace, "started", false, "attempt", s.attempt)
	s.host, s.workspace, s.agentLive = host, "", false
	return true
}

// hostName renders a host for logs.
func hostName(host string) string {
	if host == LocalHost {
		return "local"
	}
	return host
}

// validRemotePlacement checks the host fields of a checkpoint read from disk.
// The worker host's root is not known here, so only the final path element,
// which must be the issue's own key, is verified.
func validRemotePlacement(saved checkpoint) error {
	if !saved.Placed || strings.ContainsFunc(saved.Host, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("invalid checkpoint host %q", saved.Host)
	}
	dir := saved.Workspace
	if dir != "" && (!path.IsAbs(dir) || path.Clean(dir) != dir || path.Base(dir) != SanitizeKey(saved.Key)) {
		return fmt.Errorf("invalid workspace %q on worker host %s", dir, saved.Host)
	}
	return nil
}
