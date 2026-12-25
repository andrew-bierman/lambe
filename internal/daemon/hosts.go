package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/worker"
)

// hostPool is the placement pool of one process and the worker hosts it was
// built from. The stores of a Mux share one, so a host's limits and health
// checks do not multiply with the number of stores.
type hostPool struct {
	*placement.Pool
	cfg   *config.Config
	hosts []config.Host
}

// newHostPool builds the pool. Its worker hosts are unusable until start. With
// no worker hosts it still applies lambe/requires: labels to this machine.
func newHostPool(cfg *config.Config, machine string, localOnly bool, log *slog.Logger) (*hostPool, error) {
	p := &hostPool{cfg: cfg}
	opts := placement.Options{Machine: machine, Log: log}
	if cfg != nil {
		opts.Capabilities, opts.Worker = cfg.Capabilities, cfg.Worker
		if !localOnly {
			p.hosts = cfg.WorkerHosts()
		}
	}
	if len(p.hosts) == 0 {
		opts.Worker.Local = true
	}
	for _, h := range p.hosts {
		if h.Name == machine {
			return nil, fmt.Errorf("worker host %q has this machine's name; rename one of them", h.Name)
		}
	}
	opts.Hosts, opts.Probe = p.hosts, workerProbe(cfg)
	p.Pool = placement.NewPool(opts)
	return p, nil
}

// start checks every host once, so recovery knows which ones answer, and then
// keeps checking until ctx ends.
func (p *hostPool) start(ctx context.Context) {
	p.Refresh(ctx)
	go p.Run(ctx)
}

// connect returns access to every worker host. A non-empty subdir separates
// workspaces from those of other stores, which can use the same issue ids.
func (p *hostPool) connect(subdir string, log *slog.Logger) (hostLookup, error) {
	hosts := make(map[string]*worker.Host, len(p.hosts))
	for _, h := range p.hosts {
		transport, err := workerTransport(p.cfg, h)
		if err != nil {
			return nil, fmt.Errorf("worker host %s: %w", h.Name, err)
		}
		if subdir != "" {
			h.WorkspaceRoot = strings.TrimRight(h.WorkspaceRoot, "/") + "/" + subdir
		}
		if hosts[h.Name], err = worker.New(h, worker.Options{Transport: transport, Log: log}); err != nil {
			return nil, err
		}
	}
	return func(name string) (*worker.Host, error) {
		if h, ok := hosts[name]; ok {
			return h, nil
		}
		return nil, fmt.Errorf("worker host %q is not configured", name)
	}, nil
}

// wireHosts routes the runner, gates, and loop through the placement pool.
func (b *loopBuilder) wireHosts(filtered *FilteredTracker) error {
	d := b.d
	var pool *hostPool
	var store, subdir string
	if d.opts.mux != nil {
		pool = d.opts.mux.mux.hosts
		store, subdir = d.opts.mux.name, strings.TrimSuffix(b.lockName, ".lock")
	} else {
		var err error
		if pool, err = newHostPool(d.config(), d.opts.Machine, d.opts.SymphonyProfile, d.log); err != nil {
			return err
		}
		pool.start(b.runCtx)
	}
	hosts, err := pool.connect(subdir, d.log)
	if err != nil {
		return err
	}
	b.loop.Hosts = pool.Scope(store, func(name string) (symphony.Workspaces, error) {
		h, err := hosts(name)
		if err != nil {
			return nil, err // not a typed nil in the interface
		}
		return h, nil
	})
	filtered.Eligible, d.eligible = pool.Eligible, pool.Eligible
	useWorkerHosts(&d.asm, hosts)
	return nil
}

// workerTransport returns the stdio-capable transport of a worker host.
func workerTransport(cfg *config.Config, h config.Host) (remote.Streamer, error) {
	transport, err := remote.New(remote.Options{Kind: h.Transport, Target: h.Target, ConnectTimeout: cfg.Worker.ProbeTimeout})
	if err != nil {
		return nil, err
	}
	streamer, ok := transport.(remote.Streamer)
	if !ok {
		return nil, fmt.Errorf("transport %s cannot carry an agent", h.Transport)
	}
	return streamer, nil
}

func workerProbe(cfg *config.Config) placement.Probe {
	return placement.SSHProbe(func(h config.Host) (remote.Transport, error) { return workerTransport(cfg, h) })
}

const hostsNeedRestart = "worker host, worker, or capability changes take effect after a daemon restart"

// hostsChanged reports whether settings the pool reads only at startup
// differ between two configurations.
func hostsChanged(old, updated *config.Config) bool {
	return !reflect.DeepEqual(old.WorkerHosts(), updated.WorkerHosts()) ||
		!reflect.DeepEqual(old.Capabilities, updated.Capabilities) || old.Worker != updated.Worker
}

// ErrHarnessMissing reports a worker host without the configured agent.
var ErrHarnessMissing = errors.New("agent not found on worker host")

// findCommands prints each argument that is not a command in a login shell
// with the host's configured environment, the one agents start in.
const findCommands = `exec sh -lc 'eval "$1"; shift
for name in "$@"; do command -v "$name" >/dev/null 2>&1 || printf "\nlambe-missing=%s\n" "$name"; done' lambe "$@"`

// CheckWorkerHost reports whether a worker host answers and has every
// configured agent's executable.
func CheckWorkerHost(ctx context.Context, cfg *config.Config, h config.Host) (placement.Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*cfg.Worker.ProbeTimeout)
	defer cancel()
	health, err := workerProbe(cfg)(ctx, h)
	if err != nil {
		return health, err
	}
	var exports strings.Builder
	for _, entry := range h.Env {
		name, value, _ := strings.Cut(entry, "=")
		exports.WriteString("export " + name + "=" + remote.Quote(value) + "\n")
	}
	args := []string{exports.String()}
	for _, name := range cfg.Harnesses() {
		one := *cfg
		one.Harness = name
		argv, err := HarnessCommand(&one)
		if err != nil {
			return health, err
		}
		args = append(args, argv[0])
	}
	transport, err := workerTransport(cfg, h)
	if err != nil {
		return health, err
	}
	res, err := transport.Run(ctx, remote.Command{Script: findCommands, Args: args})
	if err != nil {
		return health, err
	}
	if res.ExitCode != 0 {
		return health, fmt.Errorf("agent lookup exited %d", res.ExitCode)
	}
	var missing []string
	for line := range strings.Lines(string(res.Stdout)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "lambe-missing="); ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return health, fmt.Errorf("%w: %s", ErrHarnessMissing, strings.Join(missing, ", "))
	}
	return health, nil
}
