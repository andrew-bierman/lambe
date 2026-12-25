package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/worker"
)

// wireHosts builds the placement pool, routes the runner, gates, and loop
// through it, and starts its health checks. The first checks finish before it
// returns, so recovery already knows which hosts answer. The pool also applies
// lambe/requires: labels when there are no worker hosts.
func (b *loopBuilder) wireHosts(filtered *FilteredTracker) error {
	d, cfg := b.d, b.d.config()
	opts := placement.Options{Machine: d.opts.Machine, Log: d.log}
	if cfg != nil {
		opts.Capabilities, opts.Worker = cfg.Capabilities, cfg.Worker
		if !d.opts.SymphonyProfile {
			opts.Hosts = cfg.WorkerHosts()
		}
	}
	if len(opts.Hosts) == 0 {
		opts.Worker.Local = true
	}

	hosts := make(map[string]*worker.Host, len(opts.Hosts))
	for _, h := range opts.Hosts {
		if h.Name == d.opts.Machine {
			return fmt.Errorf("worker host %q has this machine's name; rename one of them", h.Name)
		}
		transport, err := workerTransport(cfg, h)
		if err != nil {
			return fmt.Errorf("worker host %s: %w", h.Name, err)
		}
		if hosts[h.Name], err = worker.New(h, worker.Options{Transport: transport, Log: d.log}); err != nil {
			return err
		}
	}
	lookup := func(name string) (*worker.Host, error) {
		if h, ok := hosts[name]; ok {
			return h, nil
		}
		return nil, fmt.Errorf("worker host %q is not configured", name)
	}
	opts.Workspaces = func(name string) (symphony.Workspaces, error) {
		h, err := lookup(name)
		if err != nil {
			return nil, err // not a typed nil in the interface
		}
		return h, nil
	}
	opts.Probe = workerProbe(cfg)

	pool := placement.NewPool(opts)
	filtered.Eligible = pool.Eligible
	d.eligible = pool.Eligible
	b.loop.Hosts = pool
	useWorkerHosts(&d.asm, lookup)
	pool.Refresh(b.runCtx)
	go pool.Run(b.runCtx)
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
