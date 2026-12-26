package daemon

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/worker"
)

const (
	// remoteReadTimeout is the least time an app-server request on a worker
	// host may take: the first one also waits for ssh and a login shell.
	remoteReadTimeout = 30 * time.Second
	// remoteClientDir is the working directory of local ssh clients. The
	// workspace does not exist on this host.
	remoteClientDir = "/"
	// sshFailed is ssh's own exit status when the connection fails.
	sshFailed = 255
)

// hostLookup returns a configured worker host by name.
type hostLookup func(name string) (*worker.Host, error)

// useWorkerHosts lets the first-party runner and gates in asm act on worker
// hosts. Other implementations are left alone. Call it before the loop runs.
func useWorkerHosts(asm *Assembly, hosts hostLookup) {
	if runner, ok := asm.Runner.(*harnessRunner); ok {
		runner.hosts = hosts
	}
	if gates, ok := asm.Gates.(*gate.Runner); ok {
		gates.Remote = remoteGates(hosts)
	}
}

// remoteGates adapts worker hosts to the gate runner's executor seam.
func remoteGates(hosts hostLookup) func(string) (gate.RemoteExecFunc, error) {
	return func(name string) (gate.RemoteExecFunc, error) {
		host, err := hosts(name)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, dir, command string, env []string, timeout time.Duration) (string, error) {
			out, err := host.Run(ctx, worker.Command{Dir: dir, Script: command, Env: env, Timeout: timeout})
			var exit *worker.ExitError
			if errors.As(err, &exit) {
				return out, &gate.ExitFailure{Code: exit.Code, Output: exit.Output}
			}
			return out, err
		}, nil
	}
}

// remoteAgent is the agent behind a driver whose process is an ssh client.
// Closing that driver ends only the client, so the agent is stopped too.
type remoteAgent struct {
	agent *worker.Agent
	// client is the ssh client's process group, zero before it starts.
	client atomic.Int64

	once  sync.Once
	state worker.AgentState
	err   error
}

// prepareAgent readies the request's host for one agent launch.
func (r *harnessRunner) prepareAgent(ctx context.Context, req symphony.TurnRequest) (*remoteAgent, error) {
	if r.hosts == nil {
		return nil, fmt.Errorf("worker host %s: no worker hosts are available", req.Host)
	}
	host, err := r.hosts(req.Host)
	if err != nil {
		return nil, err
	}
	agent, err := host.PrepareAgent(ctx, req.Workspace, r.remoteEnvironment(req))
	if err != nil {
		return nil, err
	}
	return &remoteAgent{agent: agent}, nil
}

// remoteEnvironment lists the overrides for an agent on a worker host. The
// daemon's own environment stays here.
func (r *harnessRunner) remoteEnvironment(req symphony.TurnRequest) []string {
	name, cfg := r.harnessFor(req)
	if cfg == nil {
		return agentOverrides(nil, config.GitIdentity{})
	}
	overlay := cfg.Profile(name).Env
	if req.Run != nil {
		overlay = append(slices.Clone(overlay), req.Run.Env...)
	}
	env := agentOverrides(overlay, cfg.Git)
	if r.workflow != nil {
		_, env = symphonyChildEnvironment(r.workflow(), env)
	}
	return env
}

// persist wraps a driver's persist seam to note the ssh client's group.
func (a *remoteAgent) persist(next func(int, string) error) func(int, string) error {
	return func(pgid int, session string) error {
		a.client.Store(int64(pgid))
		if next == nil {
			return nil
		}
		return next(pgid, session)
	}
}

// disconnected reports whether the ssh client started and has since exited.
func (a *remoteAgent) disconnected() bool {
	pgid := int(a.client.Load())
	return pgid != 0 && !proc.GroupAlive(pgid)
}

// stop ends the agent on its host, once.
func (a *remoteAgent) stop(ctx context.Context) (worker.AgentState, error) {
	a.once.Do(func() { a.state, a.err = a.agent.Stop(ctx) })
	return a.state, a.err
}

// failBeforePrompt stops a remote agent that cannot be prompted and decides
// whether its connection was to blame. The result then wraps
// remote.ErrUnreachable, so the run can move without costing an attempt.
// dropped means the ssh client exited after the agent had started.
func (r *harnessRunner) failBeforePrompt(ctx context.Context, sessionID string, sd *supervisedDriver, cause error, dropped bool) error {
	state, err := r.retire(sessionID, sd)
	if ctx.Err() != nil {
		return cause
	}
	if errors.Is(err, remote.ErrUnreachable) {
		return fmt.Errorf("%w (%w)", cause, err)
	}
	var exit *exec.ExitError
	if errors.As(cause, &exit) && exit.ExitCode() == sshFailed {
		dropped = true
	}
	// An agent that exited may have used status 255 itself. One that never
	// started, or outlived its client, proves that the connection failed.
	if dropped && err == nil && state != worker.AgentExited {
		return fmt.Errorf("%w: ssh connection lost: %w", remote.ErrUnreachable, cause)
	}
	return cause
}
