package placement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// Fallbacks for a Worker built without the configuration defaults.
const (
	defaultProbeInterval = 30 * time.Second
	defaultProbeTimeout  = 10 * time.Second
)

// Options configures a Pool.
type Options struct {
	// Machine names the daemon's own machine.
	Machine string
	// Capabilities describe the daemon's own machine.
	Capabilities []string
	// Worker tunes placement.
	Worker config.Worker
	// Hosts are the worker hosts in preference order; see
	// config.Config.WorkerHosts.
	Hosts []config.Host
	// Workspaces returns the workspace operations of a configured host.
	Workspaces func(host string) (symphony.Workspaces, error)
	// Probe checks one host's health and load.
	Probe Probe
	// Log receives online and offline transitions; nil uses slog.Default.
	Log *slog.Logger
	// Now is the clock for the offline grace; nil uses time.Now.
	Now func() time.Time
}

// host is one place runs can go. Its first four fields never change.
type host struct {
	name         string // symphony.LocalHost for the daemon's machine
	label        string // the name labels use
	capabilities []string
	cfg          config.Host
	limit        int // zero is unlimited

	active int
	online bool
	known  bool // health was established at least once
	health Health
	// offlineSince starts the current outage; zero while online or unknown.
	offlineSince time.Time
	// reports counts ReportUnreachable calls, so a probe that began before
	// one cannot undo it.
	reports int
}

func (h *host) local() bool { return h.name == symphony.LocalHost }
func (h *host) full() bool  { return h.limit > 0 && h.active >= h.limit }

func (h *host) overloaded() bool {
	return h.cfg.MaxLoad > 0 && h.health.CPUs > 0 && h.health.Load/float64(h.health.CPUs) > h.cfg.MaxLoad
}

// Pool places runs on the daemon's machine and its worker hosts. It
// implements symphony.HostPool and is safe for concurrent use.
type Pool struct {
	opts   Options
	mu     sync.Mutex
	hosts  []*host // the daemon's machine first, then configuration order
	byName map[string]*host
	slots  map[string]*host
}

var _ symphony.HostPool = (*Pool)(nil)

// NewPool returns a pool in which every worker host is unusable until its
// first probe; call Refresh or Run.
func NewPool(opts Options) *Pool {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Worker.ProbeInterval <= 0 {
		opts.Worker.ProbeInterval = defaultProbeInterval
	}
	if opts.Worker.ProbeTimeout <= 0 {
		opts.Worker.ProbeTimeout = defaultProbeTimeout
	}
	p := &Pool{
		opts:   opts,
		hosts:  make([]*host, 0, len(opts.Hosts)+1),
		byName: make(map[string]*host, len(opts.Hosts)+1),
		slots:  map[string]*host{},
	}
	local := &host{
		name: symphony.LocalHost, label: opts.Machine, capabilities: opts.Capabilities,
		limit: opts.Worker.LocalMaxConcurrent, online: true, known: true,
	}
	p.hosts = append(p.hosts, local)
	p.byName[local.name] = local
	for _, cfg := range opts.Hosts {
		h := &host{
			name: cfg.Name, label: cfg.Name, capabilities: cfg.Capabilities,
			cfg: cfg, limit: max(1, cfg.MaxConcurrent),
		}
		p.hosts = append(p.hosts, h)
		if _, exists := p.byName[h.name]; !exists {
			p.byName[h.name] = h
		}
	}
	return p
}

// eligible reports whether h may take new work under rules, whatever its
// health and capacity.
func (p *Pool) eligible(h *host, rules Rules) bool {
	return (!h.local() || p.opts.Worker.Local) && rules.Allows(h.label, h.capabilities)
}

// Eligible reports whether any configured machine could ever run an issue
// with these labels, ignoring health and capacity.
func (p *Pool) Eligible(labels []string) bool {
	rules := ParseRules(labels)
	for _, h := range p.hosts {
		if p.eligible(h, rules) {
			return true
		}
	}
	return false
}

func (p *Pool) find(name string) *host {
	return p.byName[name]
}

// Reserve implements symphony.HostPool. Work already placed on the daemon's
// machine stays there even if its labels change. Work placed on a worker host
// stays while the host is eligible and reachable, and started work also waits
// out an outage up to the offline grace.
func (p *Pool) Reserve(req symphony.HostRequest) (string, error) {
	return p.reserve(req.Issue.ID, req)
}

func (p *Pool) reserve(id string, req symphony.HostRequest) (string, error) {
	rules := ParseRules(Labels(req.Issue))
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.slots[id]; h != nil {
		return h.name, nil
	}
	take := func(h *host) (string, error) {
		h.active++
		p.slots[id] = h
		return h.name, nil
	}

	var previous *host
	if req.Placed {
		previous = p.find(req.Previous)
	}
	if previous != nil && !previous.local() && !p.eligible(previous, rules) {
		previous = nil
	}
	if previous != nil {
		switch {
		case previous.online && !previous.full():
			return take(previous)
		case previous.online && (req.Started || previous.local()):
			return "", fmt.Errorf("%w: %s is at its concurrency limit", symphony.ErrNoHost, displayName(previous))
		case req.Started && !p.pastGrace(previous):
			return "", fmt.Errorf("%w: %s", symphony.ErrHostOffline, previous.name)
		}
	}

	var best *host
	bestScore := 0
	for _, h := range p.hosts {
		if !p.eligible(h, rules) || !h.online || h.full() || h.overloaded() {
			continue
		}
		score := rules.score(h.label, h.capabilities)
		if best == nil || score > bestScore || score == bestScore && h.active < best.active {
			best, bestScore = h, score
		}
	}
	if best != nil {
		return take(best)
	}
	if previous != nil && !previous.online {
		return "", fmt.Errorf("%w: %s, and no other host can take the run", symphony.ErrHostOffline, previous.name)
	}
	return "", symphony.ErrNoHost
}

func displayName(h *host) string {
	if h.local() {
		return "this machine"
	}
	return h.name
}

// pastGrace reports whether h has been unreachable long enough to abandon
// work started there. A host never probed has given no evidence either way.
func (p *Pool) pastGrace(h *host) bool {
	return !h.offlineSince.IsZero() && p.opts.Now().Sub(h.offlineSince) >= p.opts.Worker.OfflineGrace
}

// Release implements symphony.HostPool.
func (p *Pool) Release(issueID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.slots[issueID]; h != nil {
		h.active--
		delete(p.slots, issueID)
	}
}

// ReportUnreachable implements symphony.HostPool. The host stays offline
// until a probe that starts after the report succeeds.
func (p *Pool) ReportUnreachable(name string, cause error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.find(name)
	if h == nil || h.local() {
		return
	}
	h.reports++
	p.markOffline(h, cause)
}

func (p *Pool) markOffline(h *host, cause error) {
	if h.known && !h.online {
		return
	}
	h.known, h.online, h.offlineSince = true, false, p.opts.Now()
	p.opts.Log.Warn("worker host offline", "host", h.name, "error", cause)
}

// Workspaces implements symphony.HostPool.
func (p *Pool) Workspaces(name string) (symphony.Workspaces, error) {
	if h := p.find(name); h == nil || h.local() {
		return nil, fmt.Errorf("worker host %q is not configured", name)
	}
	if p.opts.Workspaces == nil {
		return nil, errors.New("worker host workspaces are not wired")
	}
	return p.opts.Workspaces(name)
}

// Refresh probes every worker host at once and returns when all have
// answered or timed out.
func (p *Pool) Refresh(ctx context.Context) {
	var wg sync.WaitGroup
	for _, h := range p.hosts {
		if !h.local() {
			wg.Go(func() { p.probe(ctx, h) })
		}
	}
	wg.Wait()
}

func (p *Pool) probe(ctx context.Context, h *host) {
	p.mu.Lock()
	reports := h.reports
	p.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, p.opts.Worker.ProbeTimeout)
	defer cancel()
	health, err := p.opts.Probe(probeCtx, h.cfg)
	if ctx.Err() != nil {
		return // a stopped daemon says nothing about the host
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.markOffline(h, err)
		return
	}
	if h.reports != reports {
		return
	}
	if !h.online {
		p.opts.Log.Info("worker host online", "host", h.name, "load", health.Load, "cpus", health.CPUs)
	}
	h.known, h.online, h.offlineSince, h.health = true, true, time.Time{}, health
}

// Run probes every worker host now and then every probe interval until ctx
// ends. It returns at once when there are no worker hosts.
func (p *Pool) Run(ctx context.Context) {
	if len(p.opts.Hosts) == 0 {
		return
	}
	ticker := time.NewTicker(p.opts.Worker.ProbeInterval)
	defer ticker.Stop()
	for {
		p.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Scope is one loop's view of a Pool shared by several. Hosts, capacity, and
// health are common to all of them, while issue ids, which independent task
// stores may reuse, and workspaces are the loop's own.
type Scope struct {
	*Pool
	name       string
	workspaces func(host string) (symphony.Workspaces, error)
}

var _ symphony.HostPool = (*Scope)(nil)

// Scope returns the view for the loop called name, whose workspaces on a host
// come from the given function instead of Options.Workspaces.
func (p *Pool) Scope(name string, workspaces func(host string) (symphony.Workspaces, error)) *Scope {
	return &Scope{Pool: p, name: name, workspaces: workspaces}
}

func (s *Scope) slot(issueID string) string { return s.name + "\x00" + issueID }

// Reserve implements symphony.HostPool.
func (s *Scope) Reserve(req symphony.HostRequest) (string, error) {
	return s.reserve(s.slot(req.Issue.ID), req)
}

// Release implements symphony.HostPool.
func (s *Scope) Release(issueID string) { s.Pool.Release(s.slot(issueID)) }

// Workspaces implements symphony.HostPool.
func (s *Scope) Workspaces(host string) (symphony.Workspaces, error) { return s.workspaces(host) }
