// Package enqueue validates workflow routing for the CLI and daemon.
package enqueue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ErrInvalid describes a request that does not satisfy enqueue policy.
var ErrInvalid = errors.New("invalid enqueue request")

// Plan describes a checked workflow assignment.
type Plan struct {
	Issue    tracker.Issue
	Workflow config.NamedWorkflow
	GateDir  string
	WouldAdd bool
}

// Prepare validates a workflow and an issue before changing the tracker.
func Prepare(ctx context.Context, cfg *config.Config, tr tracker.Tracker, id, name string) (Plan, error) {
	return prepare(ctx, cfg, tr, id, name, false)
}

// PrepareMove checks the destination while allowing an existing workflow label.
func PrepareMove(ctx context.Context, cfg *config.Config, tr tracker.Tracker, id, name string) (Plan, error) {
	return prepare(ctx, cfg, tr, id, name, true)
}

func prepare(ctx context.Context, cfg *config.Config, tr tracker.Tracker, id, name string, move bool) (Plan, error) {
	if id == "" || strings.HasPrefix(id, "-") {
		return Plan{}, fmt.Errorf("%w: invalid task ID %q", ErrInvalid, id)
	}
	if len(cfg.Trackers) == 0 {
		return Plan{}, fmt.Errorf("%w: no tracker configured", ErrInvalid)
	}
	var chosen config.NamedWorkflow
	for _, route := range cfg.Workflows {
		if route.Name == name {
			chosen = route
			break
		}
	}
	if chosen.Name == "" {
		return Plan{}, fmt.Errorf("%w: no configured workflow named %q", ErrInvalid, name)
	}
	issues, err := tr.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{id}, Statuses: []tracker.Status{tracker.StatusOpen}})
	if err != nil {
		return Plan{}, err
	}
	if len(issues) != 1 || issues[0].ID != id || issues[0].Status != tracker.StatusOpen || issues[0].Assignee != "" || len(issues[0].BlockedBy) != 0 {
		return Plan{}, fmt.Errorf("%w: task %s must be open, unassigned, and unblocked", ErrInvalid, id)
	}
	for _, route := range cfg.Workflows {
		if !move && route.Label != chosen.Label && slices.Contains(issues[0].Labels, route.Label) {
			return Plan{}, fmt.Errorf("%w: task %s already has a different workflow label %q", ErrInvalid, id, route.Label)
		}
	}
	dir := cmp.Or(chosen.GateDir, cfg.Trackers[0].FormulasDir())
	specs, err := gate.LoadDir(dir)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: completion gates invalid: %w", ErrInvalid, err)
	}
	if len(specs) == 0 {
		return Plan{}, fmt.Errorf("%w: no completion gate configured in %s; add a [gate] table with a check that proves completion before starting Lambe", ErrInvalid, dir)
	}
	return Plan{Issue: issues[0], Workflow: chosen, GateDir: dir, WouldAdd: !slices.Contains(issues[0].Labels, chosen.Label)}, nil
}
