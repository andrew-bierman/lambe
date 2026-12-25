package config

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/knadh/koanf/v2"

	"github.com/andrew-bierman/lambe/internal/remote"
)

// Defaults for running agents on other hosts.
const (
	defaultOfflineGrace  = 10 * time.Minute
	defaultProbeInterval = 30 * time.Second
	defaultProbeTimeout  = 10 * time.Second
	// defaultWorkspaceRoot holds a worker host's per-issue workspaces.
	defaultWorkspaceRoot = "~/.local/state/lambe/worker-workspaces"
)

// Host is another machine this one can reach.
type Host struct {
	// Name identifies the host in labels, output, and saved state.
	Name string
	// Transport is how commands reach the host.
	Transport remote.Kind
	// Target is the ssh destination or Rex host; it defaults to Name.
	Target string
	// Capabilities are matched against task labels.
	Capabilities []string
	// StateDirs are the Lambe state directories `lambe global` queries on
	// the host; empty means the host's own default.
	StateDirs []string
	// Lambe is the host's lambe executable, used by `lambe global`.
	Lambe string
	// Worker lets this daemon run agents on the host.
	Worker bool
	// WorkspaceRoot holds per-issue workspaces on a worker host. It is
	// absolute or starts with "~/", and must be private to one daemon.
	WorkspaceRoot string
	// MaxConcurrent is the most agents this daemon runs on a worker host.
	MaxConcurrent int
	// MaxLoad is the one-minute load average per CPU above which a worker
	// host takes no new work; zero disables the check.
	MaxLoad float64
	// Env holds KEY=value entries added to hook, agent, and gate
	// environments on a worker host.
	Env []string
}

// Worker tunes placement across this host and the worker hosts.
type Worker struct {
	// Local allows runs on this host.
	Local bool
	// LocalMaxConcurrent caps runs on this host; zero means no extra cap.
	LocalMaxConcurrent int
	// OfflineGrace is how long a host holding started work must stay
	// unreachable before that work restarts elsewhere.
	OfflineGrace time.Duration
	// ProbeInterval is the health check cadence.
	ProbeInterval time.Duration
	// ProbeTimeout bounds one health check and one connection attempt.
	ProbeTimeout time.Duration
}

// WorkerHosts returns the hosts this daemon may run agents on.
func (c *Config) WorkerHosts() []Host {
	var out []Host
	for _, h := range c.Hosts {
		if h.Worker {
			out = append(out, h)
		}
	}
	return out
}

func loadHosts(k *koanf.Koanf) ([]Host, error) {
	raw := k.Get("hosts")
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	entries := k.Slices("hosts")
	if !ok || len(items) != len(entries) {
		return nil, fmt.Errorf("hosts must be a YAML list of host mappings")
	}
	hosts := make([]Host, 0, len(entries))
	for i, item := range entries {
		key := func(name string) string { return fmt.Sprintf("hosts[%d].%s", i, name) }
		h := Host{MaxConcurrent: 1}
		var transport string
		for _, field := range []struct {
			name string
			dest *string
		}{
			{"name", &h.Name},
			{"transport", &transport},
			{"target", &h.Target},
			{"lambe", &h.Lambe},
			{"workspace_root", &h.WorkspaceRoot},
		} {
			value := item.Get(field.name)
			if value == nil {
				continue
			}
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be a string", key(field.name))
			}
			*field.dest = strings.TrimSpace(text)
		}
		h.Transport = remote.Kind(transport)
		if h.Target == "" {
			h.Target = h.Name
		}
		if h.Lambe == "" {
			h.Lambe = "lambe"
		}
		if value := item.Get("worker"); value != nil {
			if h.Worker, ok = value.(bool); !ok {
				return nil, fmt.Errorf("%s must be true or false", key("worker"))
			}
		}
		if !h.Worker {
			for _, name := range []string{"workspace_root", "max_concurrent", "max_load", "env"} {
				if item.Exists(name) {
					return nil, fmt.Errorf("%s requires worker: true", key(name))
				}
			}
		} else if h.WorkspaceRoot == "" {
			h.WorkspaceRoot = defaultWorkspaceRoot
		}
		if value := item.Get("max_concurrent"); value != nil {
			if !isInt(value) {
				return nil, fmt.Errorf("%s must be an integer", key("max_concurrent"))
			}
			h.MaxConcurrent = item.Int("max_concurrent")
		}
		switch value := item.Get("max_load").(type) {
		case nil:
		case int:
			h.MaxLoad = float64(value)
		case float64:
			h.MaxLoad = value
		default:
			return nil, fmt.Errorf("%s must be a number", key("max_load"))
		}
		var err error
		for _, field := range []struct {
			name string
			dest *[]string
		}{
			{"capabilities", &h.Capabilities},
			{"state_dirs", &h.StateDirs},
			{"env", &h.Env},
		} {
			if *field.dest, err = stringList(key(field.name), item.Get(field.name)); err != nil {
				return nil, err
			}
		}
		hosts = append(hosts, h)
	}
	return hosts, nil
}

// stringList decodes an optional YAML list of non-empty strings.
func stringList(key string, raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a YAML list of strings", key)
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		text, ok := item.(string)
		if !ok || strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\x00\n\r") {
			return nil, fmt.Errorf("%s[%d] must be a non-empty single-line string", key, i)
		}
		out = append(out, text)
	}
	return out, nil
}

func validateHosts(cfg *Config) []error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	checkCapabilities := func(key string, names []string) {
		for _, name := range names {
			if !validIdentityToken(name) || strings.Contains(name, ",") {
				fail("%s: capability %q must not contain whitespace, commas, or control characters", key, name)
			}
		}
	}
	checkCapabilities("capabilities", cfg.Capabilities)

	names := map[string]bool{}
	for i, h := range cfg.Hosts {
		key := fmt.Sprintf("hosts[%d]", i)
		switch {
		case h.Name == "" || !validIdentityToken(h.Name) || strings.Contains(h.Name, ","):
			fail("%s.name must be a non-empty name without whitespace or commas, got %q", key, h.Name)
		case names[h.Name]:
			fail("%s: duplicate host name %q", key, h.Name)
		case cfg.Machine != "" && h.Name == cfg.Machine:
			fail("%s: host name %q is this machine", key, h.Name)
		}
		names[h.Name] = true
		if h.Name != "" {
			if err := remote.ValidateTarget(h.Target); err != nil {
				fail("%s.target: %w", key, err)
			}
		}
		checkCapabilities(key, h.Capabilities)
		switch h.Transport {
		case remote.KindSSH:
		case remote.KindRex:
			if h.Worker {
				fail("%s: worker hosts need transport ssh; Rex runs programs in terminals and cannot carry an agent's protocol stream", key)
			}
		default:
			fail("%s.transport must be ssh or rex, got %q", key, h.Transport)
		}
		if !h.Worker {
			continue
		}
		if h.MaxConcurrent < 1 {
			fail("%s.max_concurrent must be >= 1, got %d", key, h.MaxConcurrent)
		}
		if h.MaxLoad < 0 || math.IsNaN(h.MaxLoad) || math.IsInf(h.MaxLoad, 0) {
			fail("%s.max_load must be a non-negative number", key)
		}
		if root := h.WorkspaceRoot; (!strings.HasPrefix(root, "/") && !strings.HasPrefix(root, "~/")) ||
			strings.Trim(strings.TrimPrefix(root, "~"), "/") == "" || slices.Contains(strings.Split(root, "/"), "..") {
			fail("%s.workspace_root must be a directory below / or ~/ without .. segments, got %q", key, root)
		}
		for j, entry := range h.Env {
			if name, _, ok := strings.Cut(entry, "="); !ok || !validEnvName(name) {
				fail("%s.env[%d] must be a KEY=value string", key, j)
			}
		}
	}

	w := cfg.Worker
	if !w.Local && len(cfg.WorkerHosts()) == 0 {
		fail("worker.local: false needs at least one host with worker: true")
	}
	if w.LocalMaxConcurrent < 0 {
		fail("worker.local_max_concurrent must not be negative, got %d", w.LocalMaxConcurrent)
	}
	if w.OfflineGrace < 0 {
		fail("worker.offline_grace must not be negative, got %s", w.OfflineGrace)
	}
	if w.ProbeInterval <= 0 || w.ProbeTimeout <= 0 {
		fail("worker.probe_interval and worker.probe_timeout must be positive")
	}
	return errs
}

func validEnvName(name string) bool {
	for i, r := range name {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}
