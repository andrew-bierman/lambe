package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Multiplex defaults. The worker cap equals the per-workflow default, so
// adding stores to one daemon never raises the host's agent count by itself.
const (
	defaultMultiplexWorkers  = 10
	defaultMultiplexIdlePoll = 5 * time.Minute
)

// Multiplex configures one daemon supervising many independent task stores.
type Multiplex struct {
	// Enable supervises every configured tracker instead of only the first.
	Enable bool
	// MaxWorkers caps agent workers across all stores.
	MaxWorkers int
	// IdlePoll is the longest a quiet store goes between tracker scans.
	IdlePoll time.Duration
}

// Multiplexed reports whether one daemon supervises several stores. A single
// tracker is always supervised directly, whatever multiplex.enable says.
func (c *Config) Multiplexed() bool { return c.Multiplex.Enable && len(c.Trackers) > 1 }

// UseWorkflow selects one workflow file for the whole configuration,
// including every multiplexed store without its own workflow_path.
func (c *Config) UseWorkflow(path string) {
	c.WorkflowPath, c.sharedWorkflow, c.chosenWorkflow = path, path, path
}

// KeepWorkflow repeats the UseWorkflow selection made on running, if any, so
// that a configuration reloaded from its file does not undo it.
func (c *Config) KeepWorkflow(running *Config) {
	if running.chosenWorkflow != "" {
		c.UseWorkflow(running.chosenWorkflow)
	}
}

// Stores narrows a multiplexed configuration to one configuration per
// tracker, in file order. Every per-instance path (lock, checkpoints,
// snapshots) derives from the tracker list, so the results are isolated from
// each other. Each store also claims under its own actor, "<actor>/<store>":
// trackers treat a repeated claim by one actor as idempotent, so two stores
// that reach the same database must not share an identity.
//
// A store's workflow is its workflow_path, else the configuration's explicit
// workflow_path or first named workflow, else WORKFLOW.md in the store's
// directory, else the one in the user config directory. The working directory
// is not searched, because it belongs to at most one store.
//
// A configuration that is not multiplexed is returned unchanged.
func (c *Config) Stores(hostname func() (string, error)) []*Config {
	if !c.Multiplexed() {
		return []*Config{c}
	}
	machine, actor := c.Identity(hostname)
	out := make([]*Config, 0, len(c.Trackers))
	for _, tr := range c.Trackers {
		one := *c
		one.Trackers = []Tracker{tr}
		one.Multiplex = Multiplex{}
		one.Store = tr.Name
		one.Machine = machine
		one.Actor = actor + "/" + tr.Name
		one.WorkflowPath = c.storeWorkflow(tr)
		out = append(out, &one)
	}
	return out
}

// StoreNames lists the configured tracker names in file order.
func (c *Config) StoreNames() []string {
	names := make([]string, 0, len(c.Trackers))
	for _, tr := range c.Trackers {
		names = append(names, tr.Name)
	}
	return names
}

func (c *Config) storeWorkflow(tr Tracker) string {
	if tr.WorkflowPath != "" {
		return tr.WorkflowPath
	}
	if c.sharedWorkflow != "" {
		return c.sharedWorkflow
	}
	own := filepath.Join(tr.Path, "WORKFLOW.md")
	if abs, err := filepath.Abs(own); err == nil {
		own = abs
	}
	if _, err := os.Stat(own); err == nil {
		return own
	}
	if dir, err := os.UserConfigDir(); err == nil {
		user := filepath.Join(dir, "lambe", "WORKFLOW.md")
		if _, err := os.Stat(user); err == nil {
			return user
		}
	}
	return own
}

func validateMultiplex(cfg *Config) []error {
	if !cfg.Multiplex.Enable {
		return nil
	}
	var errs []error
	if cfg.Multiplex.MaxWorkers < 1 {
		errs = append(errs, fmt.Errorf("multiplex.max_workers must be >= 1, got %d", cfg.Multiplex.MaxWorkers))
	}
	if tick := time.Duration(cfg.Supervisor.TickSeconds) * time.Second; cfg.Multiplex.IdlePoll < tick {
		errs = append(errs, fmt.Errorf("multiplex.idle_poll (%s) must be at least the tick interval (%s)", cfg.Multiplex.IdlePoll, tick))
	}
	seen := make(map[string]string, len(cfg.Trackers))
	for _, tr := range cfg.Trackers {
		// The name is part of the store's actor and of "<store>/<issue>".
		if strings.Contains(tr.Name, "/") || !validIdentityToken(tr.Name) {
			errs = append(errs, fmt.Errorf("tracker %q: a multiplexed store name must not contain \"/\", whitespace, or control characters", tr.Name))
		}
		key := storeKey(tr)
		if other, dup := seen[key]; dup {
			errs = append(errs, fmt.Errorf("tracker %q: same store as tracker %q", tr.Name, other))
			continue
		}
		seen[key] = tr.Name
	}
	return errs
}

// storeKey identifies a store by its resolved directory and command.
func storeKey(tr Tracker) string {
	path := tr.Path
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path + "\x00" + strings.Join(tr.Command, "\x00")
}
