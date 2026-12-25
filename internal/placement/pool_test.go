package placement_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

var errDown = errors.New("connection refused")

// cluster is a set of scripted worker hosts on an injected clock.
type cluster struct {
	mu     sync.Mutex
	now    time.Time
	down   map[string]bool
	health map[string]placement.Health
	logs   bytes.Buffer
}

func newCluster() *cluster {
	return &cluster{now: time.Unix(1_000_000, 0), down: map[string]bool{}, health: map[string]placement.Health{}}
}

func (c *cluster) clock() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *cluster) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *cluster) setDown(host string, down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down[host] = down
}

func (c *cluster) isDown(host string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.down[host]
}

func (c *cluster) probe(_ context.Context, h config.Host) (placement.Health, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down[h.Name] {
		return placement.Health{}, errDown
	}
	return c.health[h.Name], nil
}

// Write implements io.Writer for the pool's log.
func (c *cluster) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logs.Write(p)
}

func (c *cluster) logged(text string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(c.logs.String(), text)
}

const grace = 10 * time.Minute

// options describes a laptop daemon with a mac worker and two linux workers.
func (c *cluster) options() placement.Options {
	return placement.Options{
		Machine:      "laptop",
		Capabilities: []string{"local-only"},
		Worker:       config.Worker{Local: true, OfflineGrace: grace, ProbeInterval: time.Minute, ProbeTimeout: time.Second},
		Hosts: []config.Host{
			{Name: "mini", MaxConcurrent: 1, Capabilities: []string{"macos", "xcode"}},
			{Name: "box", MaxConcurrent: 2, MaxLoad: 1, Capabilities: []string{"linux", "gpu"}},
			{Name: "nuc", MaxConcurrent: 2, Capabilities: []string{"linux"}},
		},
		Probe: c.probe,
		Now:   c.clock,
		Log:   slog.New(slog.NewTextHandler(c, nil)),
	}
}

func issue(id string, labels ...string) tracker.Issue {
	return tracker.Issue{ID: id, Labels: labels}
}

func mustReserve(t *testing.T, p *placement.Pool, want string, req symphony.HostRequest) {
	t.Helper()
	got, err := p.Reserve(req)
	if err != nil || got != want {
		t.Fatalf("Reserve(%+v) = %q, %v; want %q", req, got, err, want)
	}
}

func TestReserveNewWork(t *testing.T) {
	t.Parallel()
	const local = symphony.LocalHost
	tests := []struct {
		name    string
		labels  []string
		setup   func(*cluster, *placement.Options)
		busy    []string // hosts each given one run beforehand
		want    string
		wantErr error
	}{
		{name: "local first when equal", want: local},
		{name: "fewest active before local", busy: []string{"laptop"}, want: "mini"},
		{name: "config order breaks ties", labels: []string{"lambe/requires:linux"}, want: "box"},
		{name: "fewest active before config order", labels: []string{"lambe/requires:linux"}, busy: []string{"box"}, want: "nuc"},
		{name: "every requirement must match", labels: []string{"lambe/requires:gpu", "lambe/requires:macos"}, wantErr: symphony.ErrNoHost},
		{name: "requires a local capability", labels: []string{"lambe/requires:local-only"}, want: local},
		{name: "requires is not a host name", labels: []string{"lambe/requires:mini"}, wantErr: symphony.ErrNoHost},
		{name: "machine pins a worker", labels: []string{"lambe/machine:nuc"}, want: "nuc"},
		{name: "machine pins the daemon's host", labels: []string{"lambe/machine:laptop"}, busy: []string{"laptop"}, want: local},
		{name: "conflicting machines", labels: []string{"lambe/machine:nuc", "lambe/machine:mini"}, wantErr: symphony.ErrNoHost},
		{name: "prefers a capability", labels: []string{"lambe/prefers:gpu"}, want: "box"},
		{name: "prefers a host by name", labels: []string{"lambe/prefers:nuc"}, want: "nuc"},
		{name: "most preferences win over load", labels: []string{"lambe/prefers:linux", "lambe/prefers:gpu"}, busy: []string{"box"}, want: "box"},
		{name: "a repeated preference counts once", labels: []string{"lambe/prefers:macos", "lambe/prefers:macos", "lambe/prefers:gpu", "lambe/prefers:linux"}, want: "box"},
		{name: "unmatched preference is ignored", labels: []string{"lambe/prefers:mainframe"}, want: local},
		{name: "full pinned host waits", labels: []string{"lambe/machine:mini"}, busy: []string{"mini"}, wantErr: symphony.ErrNoHost},
		{
			name: "local disabled", want: "mini",
			setup: func(_ *cluster, o *placement.Options) { o.Worker.Local = false },
		},
		{
			name: "local cap", labels: []string{"lambe/prefers:laptop"}, busy: []string{"laptop"}, want: "mini",
			setup: func(_ *cluster, o *placement.Options) { o.Worker.LocalMaxConcurrent = 1 },
		},
		{
			name: "overloaded host takes nothing new", labels: []string{"lambe/requires:linux"}, want: "nuc",
			setup: func(c *cluster, _ *placement.Options) { c.health["box"] = placement.Health{Load: 9, CPUs: 8} },
		},
		{
			name: "load at the limit is allowed", labels: []string{"lambe/requires:linux"}, want: "box",
			setup: func(c *cluster, _ *placement.Options) { c.health["box"] = placement.Health{Load: 8, CPUs: 8} },
		},
		{
			name: "unknown load is not overload", labels: []string{"lambe/requires:linux"}, want: "box",
			setup: func(c *cluster, _ *placement.Options) { c.health["box"] = placement.Health{Load: 99} },
		},
		{
			name: "offline host is skipped", labels: []string{"lambe/requires:linux"}, want: "nuc",
			setup: func(c *cluster, _ *placement.Options) { c.down["box"] = true },
		},
		{
			name: "pinned offline host waits", labels: []string{"lambe/machine:box"}, wantErr: symphony.ErrNoHost,
			setup: func(c *cluster, _ *placement.Options) { c.down["box"] = true },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster()
			opts := c.options()
			if tt.setup != nil {
				tt.setup(c, &opts)
			}
			p := placement.NewPool(opts)
			p.Refresh(t.Context())
			for _, name := range tt.busy {
				if _, err := p.Reserve(symphony.HostRequest{Issue: issue("busy-"+name, "lambe/machine:"+name)}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := p.Reserve(symphony.HostRequest{Issue: issue("i", tt.labels...)})
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("Reserve = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestReservePlacedWork(t *testing.T) {
	t.Parallel()
	offline := func(d time.Duration) func(*cluster, *placement.Pool) {
		return func(c *cluster, p *placement.Pool) {
			c.setDown("box", true)
			p.Refresh(context.Background())
			c.advance(d)
			p.Refresh(context.Background())
		}
	}
	occupy := func(host string, n int) func(*cluster, *placement.Pool) {
		return func(_ *cluster, p *placement.Pool) {
			for i := range n {
				_, _ = p.Reserve(symphony.HostRequest{Issue: issue(host+string(rune('a'+i)), "lambe/machine:"+host)})
			}
		}
	}
	tests := []struct {
		name     string
		labels   []string
		previous string
		started  bool
		setup    func(*cluster, *placement.Pool)
		want     string
		wantErr  error
	}{
		{name: "stays although another host ranks higher", previous: "box", started: true, want: "box"},
		{name: "unstarted also stays", previous: "box", want: "box"},
		{name: "overload keeps placed work", previous: "box", setup: func(c *cluster, p *placement.Pool) {
			c.health["box"] = placement.Health{Load: 99, CPUs: 1}
			p.Refresh(context.Background())
		}, want: "box"},
		{name: "started waits for a full host", previous: "box", started: true, setup: occupy("box", 2), wantErr: symphony.ErrNoHost},
		{name: "unstarted leaves a full host", previous: "box", setup: occupy("box", 2), want: ""},
		{name: "unstarted leaves an offline host", labels: []string{"lambe/requires:linux"}, previous: "box", setup: offline(0), want: "nuc"},
		{name: "started waits within grace", previous: "box", started: true, setup: offline(grace - time.Second), wantErr: symphony.ErrHostOffline},
		{name: "started moves past grace", labels: []string{"lambe/requires:linux"}, previous: "box", started: true, setup: offline(grace), want: "nuc"},
		{name: "pinned never moves", labels: []string{"lambe/machine:box"}, previous: "box", started: true, setup: offline(100 * grace), wantErr: symphony.ErrHostOffline},
		{name: "past grace with nowhere to go waits", labels: []string{"lambe/requires:gpu"}, previous: "box", started: true, setup: offline(grace), wantErr: symphony.ErrHostOffline},
		{name: "recovery restarts the grace", previous: "box", started: true, setup: func(c *cluster, p *placement.Pool) {
			offline(grace)(c, p)
			c.setDown("box", false)
			p.Refresh(context.Background())
			offline(time.Second)(c, p)
		}, wantErr: symphony.ErrHostOffline},
		{name: "unconfigured host moves", labels: []string{"lambe/requires:linux"}, previous: "gone", started: true, want: "box"},
		{name: "changed labels move", labels: []string{"lambe/requires:macos"}, previous: "box", started: true, want: "mini"},
		{name: "local is sticky", labels: []string{"lambe/machine:nuc"}, previous: symphony.LocalHost, want: symphony.LocalHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster()
			p := placement.NewPool(c.options())
			p.Refresh(t.Context())
			if tt.setup != nil {
				tt.setup(c, p)
			}
			got, err := p.Reserve(symphony.HostRequest{Issue: issue("i", tt.labels...), Placed: true, Previous: tt.previous, Started: tt.started})
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("Reserve = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestReserveIsIdempotentAndReleaseFreesOneSlot(t *testing.T) {
	t.Parallel()
	c := newCluster()
	p := placement.NewPool(c.options())
	p.Refresh(t.Context())
	first := symphony.HostRequest{Issue: issue("a", "lambe/machine:mini")}
	second := symphony.HostRequest{Issue: issue("b", "lambe/machine:mini")}
	mustReserve(t, p, "mini", first)
	mustReserve(t, p, "mini", first)
	if _, err := p.Reserve(second); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("second run on a full host: %v", err)
	}
	p.Release("never-reserved")
	p.Release("a")
	p.Release("a")
	mustReserve(t, p, "mini", second)
	if _, err := p.Reserve(first); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("double release freed a second slot: %v", err)
	}
}

func TestScopesShareCapacityButNotIssues(t *testing.T) {
	t.Parallel()
	c := newCluster()
	p := placement.NewPool(c.options())
	p.Refresh(t.Context())
	spaces := func(store string) func(string) (symphony.Workspaces, error) {
		return func(host string) (symphony.Workspaces, error) { return nil, errors.New(store + " " + host) }
	}
	one, two := p.Scope("one", spaces("one")), p.Scope("two", spaces("two"))
	same := symphony.HostRequest{Issue: issue("same", "lambe/machine:mini")}
	if host, err := one.Reserve(same); err != nil || host != "mini" {
		t.Fatalf("first store = %q, %v", host, err)
	}
	// One slot: another store's issue with the same id is another run.
	if _, err := two.Reserve(same); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("second store on a full host: %v", err)
	}
	two.Release("same")
	if _, err := two.Reserve(same); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("one store released another's slot: %v", err)
	}
	one.Release("same")
	if host, err := two.Reserve(same); err != nil || host != "mini" {
		t.Fatalf("second store after release = %q, %v", host, err)
	}
	if _, err := two.Workspaces("mini"); err == nil || err.Error() != "two mini" {
		t.Fatalf("workspaces = %v, want the store's own", err)
	}
}

func TestUnprobedHostIsNotUsable(t *testing.T) {
	t.Parallel()
	c := newCluster()
	opts := c.options()
	opts.Worker.OfflineGrace = 0
	p := placement.NewPool(opts)
	if _, err := p.Reserve(symphony.HostRequest{Issue: issue("i", "lambe/machine:box")}); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("new work on an unprobed host: %v", err)
	}
	if _, err := p.Reserve(symphony.HostRequest{Issue: issue("i"), Placed: true, Previous: "box", Started: true}); !errors.Is(err, symphony.ErrHostOffline) {
		t.Fatalf("started work left a host nobody has probed: %v", err)
	}
}

func TestReportUnreachable(t *testing.T) {
	t.Parallel()
	c := newCluster()
	opts := c.options()
	var p *placement.Pool
	reportDuringProbe := false
	opts.Probe = func(ctx context.Context, h config.Host) (placement.Health, error) {
		if reportDuringProbe && h.Name == "box" {
			p.ReportUnreachable("box", errDown)
		}
		return c.probe(ctx, h)
	}
	p = placement.NewPool(opts)
	p.Refresh(t.Context())
	pinned := symphony.HostRequest{Issue: issue("i", "lambe/machine:box")}

	p.ReportUnreachable(symphony.LocalHost, errDown)
	p.ReportUnreachable("unknown", errDown)
	mustReserve(t, p, symphony.LocalHost, symphony.HostRequest{Issue: issue("l")})

	p.ReportUnreachable("box", errDown)
	if _, err := p.Reserve(pinned); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("reported host still used: %v", err)
	}
	reportDuringProbe = true
	p.Refresh(t.Context())
	if _, err := p.Reserve(pinned); !errors.Is(err, symphony.ErrNoHost) {
		t.Fatalf("a probe older than the report revived the host: %v", err)
	}
	reportDuringProbe = false
	p.Refresh(t.Context())
	mustReserve(t, p, "box", pinned)
}

func TestTransitionsAreLoggedOnce(t *testing.T) {
	t.Parallel()
	c := newCluster()
	p := placement.NewPool(c.options())
	for range 3 {
		p.Refresh(t.Context())
	}
	c.setDown("box", true)
	for range 3 {
		p.Refresh(t.Context())
		p.ReportUnreachable("box", errDown)
	}
	c.setDown("box", false)
	p.Refresh(t.Context())
	if online, offline := c.logged("worker host online\" host=box"), c.logged("worker host offline\" host=box"); online != 2 || offline != 1 {
		t.Fatalf("logged %d online and %d offline transitions, want 2 and 1", online, offline)
	}
}

func TestCanceledRefreshSaysNothingAboutHosts(t *testing.T) {
	t.Parallel()
	c := newCluster()
	opts := c.options()
	opts.Probe = func(ctx context.Context, h config.Host) (placement.Health, error) {
		if err := ctx.Err(); err != nil {
			return placement.Health{}, err
		}
		return c.probe(ctx, h)
	}
	p := placement.NewPool(opts)
	p.Refresh(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p.Refresh(ctx)
	mustReserve(t, p, "box", symphony.HostRequest{Issue: issue("i", "lambe/machine:box")})
}

func TestRunProbesConcurrentlyOnTheInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newCluster()
		opts := c.options()
		opts.Now = nil
		var mu sync.Mutex
		var starts []time.Duration
		began := time.Now()
		opts.Probe = func(ctx context.Context, h config.Host) (placement.Health, error) {
			mu.Lock()
			starts = append(starts, time.Since(began))
			mu.Unlock()
			if h.Name == "mini" {
				<-ctx.Done() // hangs until the probe timeout
				return placement.Health{}, ctx.Err()
			}
			return placement.Health{}, nil
		}
		p := placement.NewPool(opts)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); p.Run(ctx) }()
		synctest.Wait()
		mustReserve(t, p, "box", symphony.HostRequest{Issue: issue("i", "lambe/machine:box")})
		time.Sleep(90 * time.Second)
		cancel()
		<-done
		want := []time.Duration{0, 0, 0, time.Minute, time.Minute, time.Minute}
		if len(starts) != len(want) {
			t.Fatalf("probe starts = %v, want %v", starts, want)
		}
		for i := range want {
			if starts[i] != want[i] {
				t.Fatalf("probe starts = %v, want %v", starts, want)
			}
		}
		if c.logged("worker host offline\" host=mini") != 1 {
			t.Fatal("a probe that timed out did not mark its host offline")
		}
	})
}

func TestEligible(t *testing.T) {
	t.Parallel()
	c := newCluster()
	c.down["mini"] = true
	full := c.options()
	alone := c.options()
	alone.Hosts = nil
	noLocal := c.options()
	noLocal.Worker.Local = false
	tests := []struct {
		name   string
		opts   placement.Options
		labels []string
		want   bool
	}{
		{"no labels", alone, nil, true},
		{"offline worker still counts", full, []string{"lambe/requires:xcode"}, true},
		{"no worker has it", alone, []string{"lambe/requires:xcode"}, false},
		{"own capability", alone, []string{"lambe/requires:local-only"}, true},
		{"worker machine", full, []string{"lambe/machine:mini"}, true},
		{"foreign machine", full, []string{"lambe/machine:other"}, false},
		{"machine and requirement disagree", full, []string{"lambe/machine:mini", "lambe/requires:linux"}, false},
		{"preferences never exclude", alone, []string{"lambe/prefers:xcode"}, true},
		{"local disabled", noLocal, []string{"lambe/machine:laptop"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := placement.NewPool(tt.opts).Eligible(tt.labels); got != tt.want {
				t.Fatalf("Eligible(%v) = %v, want %v", tt.labels, got, tt.want)
			}
		})
	}
}

func TestLabelsPreferMetadataStamp(t *testing.T) {
	t.Parallel()
	is := tracker.Issue{Labels: []string{"native"}}
	if got := placement.Labels(is); len(got) != 1 || got[0] != "native" {
		t.Fatalf("native labels = %v", got)
	}
	is.Metadata = map[string]string{"labels": "a,b"}
	if got := placement.Labels(is); len(got) != 2 || got[0] != "a" {
		t.Fatalf("stamped labels = %v", got)
	}
	is.Metadata["labels"] = ""
	if got := placement.Labels(is); got != nil {
		t.Fatalf("empty stamp = %v", got)
	}
}

type fakeTransport struct {
	res remote.Result
	err error
}

func (f fakeTransport) Run(context.Context, remote.Command) (remote.Result, error) {
	return f.res, f.err
}

func TestSSHProbe(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, out string
		want      placement.Health
	}{
		{"linux", "\nlambe-cpus=32\nlambe-load=48.52 40.1 30.0 5/1234 999\n", placement.Health{Load: 48.52, CPUs: 32}},
		{"macos sysctl", "welcome!\nlambe-cpus=10\nlambe-load={ 1.23 1.20 1.10 }\n", placement.Health{Load: 1.23, CPUs: 10}},
		{"macos sysctl decimal comma", "lambe-cpus=10\nlambe-load={ 1,23 1,20 1,10 }\n", placement.Health{Load: 1.23, CPUs: 10}},
		{"linux uptime", "lambe-cpus=4\nlambe-load= 10:01:02 up 3 days, 1 user,  load average: 0.52, 0.58, 0.59\n", placement.Health{Load: 0.52, CPUs: 4}},
		{"linux uptime decimal comma", "lambe-cpus=4\nlambe-load=10:01 up 3 days, load average: 0,52, 0,58, 0,59\n", placement.Health{Load: 0.52, CPUs: 4}},
		{"macos uptime", "lambe-cpus=4\nlambe-load=10:01  up 3 days, 2 users, load averages: 2.10 2.00 1.90\n", placement.Health{Load: 2.1, CPUs: 4}},
		{"no cpus", "lambe-cpus=\nlambe-load=1.0 1.0 1.0\n", placement.Health{}},
		{"no load", "lambe-cpus=4\nlambe-load=\n", placement.Health{}},
		{"garbage", "lambe-cpus=four\nlambe-load=NaN\n", placement.Health{}},
		{"silent", "", placement.Health{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			probe := placement.SSHProbe(func(config.Host) (remote.Transport, error) {
				return fakeTransport{res: remote.Result{Stdout: []byte(tt.out)}}, nil
			})
			got, err := probe(t.Context(), config.Host{Name: "h"})
			if err != nil || got != tt.want {
				t.Fatalf("probe = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
	for name, source := range map[string]func(config.Host) (remote.Transport, error){
		"unreachable":  func(config.Host) (remote.Transport, error) { return fakeTransport{err: remote.ErrUnreachable}, nil },
		"no transport": func(config.Host) (remote.Transport, error) { return nil, errDown },
	} {
		if _, err := placement.SSHProbe(source)(t.Context(), config.Host{}); err == nil {
			t.Errorf("%s host probed as online", name)
		}
	}
}

// TestSSHProbeRejectsAnAccountThatCannotRunCommands covers a host that accepts
// the login but whose shell refuses to run anything, like nologin.
func TestSSHProbeRejectsAnAccountThatCannotRunCommands(t *testing.T) {
	t.Parallel()
	probe := placement.SSHProbe(func(config.Host) (remote.Transport, error) {
		return fakeTransport{res: remote.Result{
			Stdout: []byte("This account is currently not available.\n"), ExitCode: 1,
		}}, nil
	})
	if health, err := probe(t.Context(), config.Host{Name: "h"}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("probe = %+v, %v; want an error with the shell's message", health, err)
	}
}

// TestSSHProbeScriptRuns runs the real script on this machine.
func TestSSHProbeScriptRuns(t *testing.T) {
	t.Parallel()
	probe := placement.SSHProbe(func(config.Host) (remote.Transport, error) { return shellTransport{}, nil })
	health, err := probe(t.Context(), config.Host{})
	if err != nil || health.CPUs < 1 {
		t.Fatalf("probe on this machine = %+v, %v", health, err)
	}
}
