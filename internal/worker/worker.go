// Package worker runs a supervised agent's workspace, hooks, process, and
// shell gates on another machine over SSH.
//
// Each operation is one ssh command running an embedded POSIX shell script.
// Killing an ssh client does not stop what it started, so the script records
// process groups in a control directory beside the workspaces: a later
// operation, or StopAgent, ends whatever an interrupted one left behind.
package worker

import (
	"context"
	"crypto/rand"
	_ "embed" // worker.sh
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

//go:embed worker.sh
var script string

const (
	// defaultStopGrace separates SIGTERM from SIGKILL for a remote agent.
	defaultStopGrace = 5 * time.Second
	// stopBound limits one agent stop: connecting, the grace period, and
	// confirming that the group is gone.
	stopBound = 30 * time.Second
	// opSlack is what an operation may take beyond its hook's own timeout,
	// mostly to connect and to delete a large workspace.
	opSlack = 2 * time.Minute
	// abortBound limits the effort to stop an operation whose caller left.
	abortBound = 5 * time.Second
	// resultPrefix marks the script's result lines, so output from the
	// host's shell startup files is ignored.
	resultPrefix = "@lambe "
)

// ErrTimeout reports a command stopped by its own time limit.
var ErrTimeout = errors.New("remote command timed out")

// ExitError reports a command that ran in a workspace and failed.
type ExitError struct {
	// Code is the exit status.
	Code int
	// Output is the combined output.
	Output string
}

// Error implements error.
func (e *ExitError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("exit status %d: %s", e.Code, e.Output))
}

// Options configures a Host.
type Options struct {
	// Transport reaches the host.
	Transport remote.Streamer
	// HookTimeout bounds each hook; zero means symphony.DefaultHookTimeout.
	HookTimeout time.Duration
	// StopGrace is how long an agent may take to exit after SIGTERM, in
	// whole seconds; zero means 5 seconds.
	StopGrace time.Duration
	// Log receives diagnostics; nil uses slog.Default.
	Log *slog.Logger
}

// Host manages the workspaces and agents of one worker host. It is safe for
// concurrent use, but operations on the same workspace must not overlap: a
// new one ends its predecessor. Agents are exempt and run beside them.
type Host struct {
	name string
	root string
	env  []string
	opts Options
}

var _ symphony.Workspaces = (*Host)(nil)

// New returns the worker host described by cfg.
func New(cfg config.Host, opts Options) (*Host, error) {
	if opts.Transport == nil {
		return nil, fmt.Errorf("worker host %s needs a streaming transport", cfg.Name)
	}
	if _, err := shellExports(cfg.Env); err != nil {
		return nil, fmt.Errorf("worker host %s: %w", cfg.Name, err)
	}
	if opts.HookTimeout <= 0 {
		opts.HookTimeout = symphony.DefaultHookTimeout
	}
	if opts.StopGrace <= 0 {
		opts.StopGrace = defaultStopGrace
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Log = opts.Log.With("host", cfg.Name)
	return &Host{name: cfg.Name, root: cfg.WorkspaceRoot, env: cfg.Env, opts: opts}, nil
}

// Name returns the host's configured name.
func (h *Host) Name() string { return h.name }

// WithHookTimeout returns the same host with another hook timeout, for a
// workflow that sets its own. Non-positive values change nothing.
func (h *Host) WithHookTimeout(timeout time.Duration) symphony.Workspaces {
	if timeout <= 0 {
		return h
	}
	other := *h
	other.opts.HookTimeout = timeout
	return &other
}

// Ensure implements symphony.Workspaces. A workspace whose creation was
// interrupted is removed and created again.
func (h *Host) Ensure(ctx context.Context, key string, hooks map[symphony.HookName]string) (*symphony.Workspace, error) {
	key = symphony.SanitizeKey(key)
	r, err := h.hookCall(ctx, "ensure", key, hooks[symphony.HookAfterCreate])
	if err != nil {
		return nil, fmt.Errorf("create workspace on %s: %w", h.name, err)
	}
	state, dir, _ := strings.Cut(r.fields["workspace"], " ")
	if state == "failed" {
		err := r.commandError()
		if err == nil {
			err = errors.New("no result")
		}
		h.opts.Log.Error("after_create hook failed, removed workspace", "key", key, "error", err)
		return nil, h.hookError(ctx, symphony.HookAfterCreate, err)
	}
	if !path.IsAbs(dir) {
		return nil, fmt.Errorf("create workspace on %s: unexpected reply %q", h.name, r.fields["workspace"])
	}
	return &symphony.Workspace{Key: key, Dir: dir, IsNew: state == "new"}, nil
}

// Remove implements symphony.Workspaces. It also stops an agent still
// running in the workspace.
func (h *Host) Remove(ctx context.Context, key string, hooks map[symphony.HookName]string) error {
	key = symphony.SanitizeKey(key)
	r, err := h.hookCall(ctx, "remove", key, hooks[symphony.HookBeforeRemove], h.grace())
	if err != nil {
		return fmt.Errorf("remove workspace on %s: %w", h.name, err)
	}
	if err := r.commandError(); err != nil {
		h.opts.Log.Warn("before_remove hook failed, removed anyway", "key", key, "error", err)
	}
	return nil
}

// RunBeforeRun implements symphony.Workspaces.
func (h *Host) RunBeforeRun(ctx context.Context, dir string, hooks map[symphony.HookName]string) error {
	return h.runHook(ctx, symphony.HookBeforeRun, dir, hooks)
}

// RunAfterRun implements symphony.Workspaces.
func (h *Host) RunAfterRun(ctx context.Context, dir string, hooks map[symphony.HookName]string) {
	if err := h.runHook(ctx, symphony.HookAfterRun, dir, hooks); err != nil {
		h.opts.Log.Warn("after_run hook failed, ignored", "dir", dir, "error", err)
	}
}

func (h *Host) runHook(ctx context.Context, name symphony.HookName, dir string, hooks map[symphony.HookName]string) error {
	if hooks[name] == "" {
		return nil
	}
	_, err := h.Run(ctx, Command{Dir: dir, Script: hooks[name], Timeout: h.opts.HookTimeout})
	return h.hookError(ctx, name, err)
}

func (h *Host) hookError(ctx context.Context, name symphony.HookName, err error) error {
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("hook %s canceled: %w", name, ctx.Err())
	case errors.Is(err, ErrTimeout):
		return fmt.Errorf("hook %s timed out after %s: %w", name, h.opts.HookTimeout, err)
	default:
		return fmt.Errorf("hook %s on %s: %w", name, h.name, err)
	}
}

// Command is one shell command to run in a workspace.
type Command struct {
	// Dir is the workspace, as returned by Ensure.
	Dir string
	// Script is run by sh -lc.
	Script string
	// Env holds KEY=value entries added after the host's own.
	Env []string
	// Timeout bounds the command on the host itself; it must be positive.
	Timeout time.Duration
}

// Run executes cmd and returns its trimmed combined output. The command's
// process group is gone when Run returns, unless the host is unreachable.
// Errors are an *ExitError for a non-zero exit, or wrap ErrTimeout,
// remote.ErrUnreachable, or the context's error.
func (h *Host) Run(ctx context.Context, cmd Command) (string, error) {
	if cmd.Timeout <= 0 {
		return "", errors.New("remote command needs a timeout")
	}
	r, err := h.call(ctx, call{
		op: "run", key: path.Base(cmd.Dir), dir: cmd.Dir, env: cmd.Env, limit: cmd.Timeout + opSlack, slot: true,
		args: []string{seconds(cmd.Timeout), cmd.Script},
	})
	if err != nil {
		return "", err
	}
	return r.output, r.commandError()
}

// StopAgent implements symphony.Workspaces.
func (h *Host) StopAgent(ctx context.Context, key string) error {
	_, err := h.stopAgent(ctx, symphony.SanitizeKey(key), "")
	return err
}

func (h *Host) stopAgent(ctx context.Context, key, id string) (AgentState, error) {
	r, err := h.call(ctx, call{op: "stop", key: key, limit: stopBound, args: []string{h.grace(), id}})
	if err != nil {
		return "", fmt.Errorf("stop agent on %s: %w", h.name, err)
	}
	return AgentState(r.fields["agent"]), nil
}

// AgentState is what Agent.Stop found on the host.
type AgentState string

// The agent states.
const (
	// AgentNone means the agent never started.
	AgentNone AgentState = "none"
	// AgentExited means the agent had already exited.
	AgentExited AgentState = "exited"
	// AgentStopped means the agent was still running and has been stopped.
	AgentStopped AgentState = "stopped"
)

// Agent is permission to launch one agent process in a workspace.
type Agent struct {
	host *Host
	dir  string
	id   string
}

// PrepareAgent stops any agent left in the workspace dir and stores env for
// the next launch in a private file on the host, which the launch deletes.
// The host's own environment entries come before env.
func (h *Host) PrepareAgent(ctx context.Context, dir string, env []string) (*Agent, error) {
	id := rand.Text()
	_, err := h.call(ctx, call{
		op: "prepare", id: id, key: path.Base(dir), dir: dir, env: env, limit: stopBound,
		args: []string{h.grace()},
	})
	if err != nil {
		return nil, fmt.Errorf("prepare agent on %s: %w", h.name, err)
	}
	return &Agent{host: h, dir: dir, id: id}, nil
}

// Argv returns the local command that runs argv in the workspace with its
// stdio attached. It works once; the host refuses a second launch, a launch
// after Stop, and a launch while another agent runs in the workspace.
func (a *Agent) Argv(argv []string) []string {
	return a.host.opts.Transport.StreamArgv(a.host.command("launch", path.Base(a.dir), a.id, a.dir, argv))
}

// Stop ends this agent, or revokes its launch, and reports what it found. It
// never affects a later agent in the same workspace. It gives up after 30
// seconds even if ctx allows more.
func (a *Agent) Stop(ctx context.Context) (AgentState, error) {
	return a.host.stopAgent(ctx, path.Base(a.dir), a.id)
}

func (h *Host) grace() string {
	return strconv.Itoa(int(math.Ceil(h.opts.StopGrace.Seconds())))
}

func (h *Host) hookCall(ctx context.Context, op, key, hook string, extra ...string) (reply, error) {
	return h.call(ctx, call{
		op: op, key: key, limit: h.opts.HookTimeout + opSlack, slot: true,
		args: append([]string{seconds(h.opts.HookTimeout), hook}, extra...),
	})
}

// call is one operation of worker.sh.
type call struct {
	op    string
	id    string // nonce; generated when empty
	key   string
	dir   string // expected workspace path, when the caller has one
	env   []string
	args  []string
	limit time.Duration
	slot  bool // the operation can be aborted
}

// reply is a completed operation's result.
type reply struct {
	fields map[string]string
	output string
}

// commandError returns how the operation's hook or command failed, if it did.
func (r reply) commandError() error {
	switch status := r.fields["hook"]; status {
	case "", "exit 0":
		return nil
	case "timeout":
		return fmt.Errorf("%w: %s", ErrTimeout, r.output)
	default:
		code, err := strconv.Atoi(strings.TrimPrefix(status, "exit "))
		if err != nil {
			return fmt.Errorf("unexpected command status %q", status)
		}
		return &ExitError{Code: code, Output: r.output}
	}
}

func (h *Host) command(op, key, id, dir string, args []string) remote.Command {
	return remote.Command{Script: script, Args: append([]string{op, h.root, key, id, dir}, args...)}
}

func (h *Host) call(ctx context.Context, c call) (reply, error) {
	if c.key != symphony.SanitizeKey(c.key) {
		return reply{}, fmt.Errorf("invalid workspace key %q", c.key)
	}
	if c.id == "" {
		c.id = rand.Text()
	}
	exports, err := shellExports(h.env, c.env)
	if err != nil {
		return reply{}, err
	}
	cmd := h.command(c.op, c.key, c.id, c.dir, c.args)
	cmd.Stdin = []byte(exports)
	callCtx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	res, err := h.opts.Transport.Run(callCtx, cmd)

	r := reply{fields: map[string]string{}, output: strings.TrimSpace(string(res.Stderr))}
	for line := range strings.Lines(string(res.Stdout)) {
		if text, ok := strings.CutPrefix(line, resultPrefix); ok && strings.HasSuffix(text, "\n") {
			name, value, _ := strings.Cut(strings.TrimSuffix(text, "\n"), " ")
			// The watchdog reports a timeout before the command's status.
			if name != "hook" || r.fields[name] != "timeout" {
				r.fields[name] = value
			}
		}
	}
	if _, ok := r.fields["done"]; ok {
		return r, nil // complete, whatever happened to the connection after
	}
	if callCtx.Err() != nil {
		if c.slot {
			h.abort(ctx, c.key, c.id)
		}
		if ctx.Err() != nil {
			return reply{}, ctx.Err()
		}
		return reply{}, fmt.Errorf("%w: no answer from %s within %s", remote.ErrUnreachable, h.name, c.limit)
	}
	if err != nil {
		return reply{}, err
	}
	return reply{}, fmt.Errorf("worker script exited %d: %s", res.ExitCode, r.output)
}

// abort stops an operation whose ssh client was killed. Failure is harmless:
// the operation has its own time limit, and the next one ends it.
func (h *Host) abort(ctx context.Context, key, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortBound)
	defer cancel()
	if _, err := h.opts.Transport.Run(ctx, h.command("abort", key, rand.Text(), "", []string{id})); err != nil {
		h.opts.Log.Debug("could not stop abandoned remote operation", "key", key, "error", err)
	}
}

// shellExports renders KEY=value entries as shell export statements.
func shellExports(lists ...[]string) (string, error) {
	var b strings.Builder
	for _, list := range lists {
		for _, entry := range list {
			name, value, ok := strings.Cut(entry, "=")
			if !ok {
				return "", errors.New("environment entry is not KEY=value")
			}
			if !validName(name) || strings.ContainsRune(value, 0) {
				// The value may be secret, so report only the name.
				return "", fmt.Errorf("invalid environment entry for %q", name)
			}
			b.WriteString("export " + name + "=" + remote.Quote(value) + "\n")
		}
	}
	return b.String(), nil
}

func validName(name string) bool {
	for i, r := range name {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}

// seconds renders d for sleep, whose POSIX form takes only whole seconds.
func seconds(d time.Duration) string {
	if d >= time.Second {
		return strconv.Itoa(int(math.Ceil(d.Seconds())))
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}
