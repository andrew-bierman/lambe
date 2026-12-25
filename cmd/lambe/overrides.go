package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/overrides"
)

// overrideFlags collects the run-setting flags of `lambe run` as KEY=VALUE
// pairs, in the order given.
type overrideFlags []string

// addOverrideFlags registers the flags on fs.
func addOverrideFlags(fs *flag.FlagSet) *overrideFlags {
	pairs := &overrideFlags{}
	for _, f := range []struct{ name, key, help string }{
		{"harness-override", "harness", "run every task on this harness"},
		{"model-override", "model", "model for the primary harness"},
		{"fallback-harness-override", "fallback_harness", "ordered failover list"},
		{"max-turns-override", "max_turns", "turn limit per attempt"},
	} {
		fs.Func(f.name, f.help, func(value string) error {
			*pairs = append(*pairs, f.key+"="+value)
			return nil
		})
	}
	fs.Func("override", "set any run setting as KEY=VALUE", func(value string) error {
		*pairs = append(*pairs, value)
		return nil
	})
	return pairs
}

// check reports malformed pairs as usage errors before anything starts.
func (o overrideFlags) check(symphonyMode bool) error {
	if len(o) == 0 {
		return nil
	}
	if symphonyMode {
		return usageError{errors.New("override flags cannot be combined with --symphony, whose settings come from WORKFLOW.md alone")}
	}
	if _, err := overrides.FromFlags(o, "", nil); err != nil {
		return usageError{err}
	}
	return nil
}

// planRuns loads a store's override layers and resolves each of its routes.
func planRuns(cfg *config.Config) (*overrides.Set, []daemon.RunPlan, error) {
	set, err := daemon.LoadOverrides(cfg)
	if err != nil {
		return nil, nil, err
	}
	plans, err := daemon.PlanRuns(cfg, set.Layers())
	return set, plans, err
}

// checkRuns verifies that every route's harness can be launched.
func checkRuns(cfg *config.Config, plans []daemon.RunPlan) error {
	return daemon.CheckRuns(cfg, plans, func(harness string, err error) {
		logging.Default().Warn("fallback harness unavailable; failover will skip it", "harness", harness, "error", err)
	})
}

// requireAnyHarness stops a multi-store daemon that could not run an agent for
// any store, such as a service with the wrong PATH. One store's missing
// harness only keeps that store down, through its preflight.
func requireAnyHarness(cfg *config.Config) error {
	var missing error
	for _, store := range cfg.Stores(os.Hostname) {
		_, plans, err := planRuns(store)
		if err != nil {
			return nil // that store's preflight reports it
		}
		if err := daemon.CheckRuns(store, plans, nil); err == nil {
			return nil
		} else if missing == nil {
			missing = err
		}
	}
	return missing
}

// runHarnesses lists every harness the store's runs can use.
func runHarnesses(plans []daemon.RunPlan) []string {
	var names []string
	for _, plan := range plans {
		for _, choice := range plan.Settings.Chain() {
			if !slices.Contains(names, choice.Name) {
				names = append(names, choice.Name)
			}
		}
	}
	return names
}

// checkOverrides reports the override files in effect and what they change.
func checkOverrides(cfg *config.Config) checkResult {
	r := checkResult{Name: "overrides"}
	set, plans, err := planRuns(cfg)
	if err != nil {
		r.Status, r.Detail = statusFail, err.Error()
		r.Fix = "correct the named setting; a running daemon keeps its last valid overrides until then"
		return r
	}
	layers := set.Layers()
	if layers.User == nil && layers.Local == nil {
		r.Status, r.Detail = statusSkip, "none (optional; "+overrides.UserPath()+")"
		return r
	}
	var details, missing []string
	err = daemon.CheckRuns(cfg, plans, func(harness string, err error) {
		missing = append(missing, fmt.Sprintf("fallback %s: %v", harness, err))
	})
	for _, plan := range plans {
		var chain []string
		for _, choice := range plan.Settings.Chain() {
			chain = append(chain, choice.String())
		}
		details = append(details, cmp.Or(plan.Role, "runs")+" use "+strings.Join(chain, " -> "))
	}
	r.Status, r.Detail = statusOK, strings.Join(details, "; ")
	if err != nil {
		missing = append([]string{err.Error()}, missing...)
		r.Status = statusFail
	} else if len(missing) > 0 {
		r.Status = statusWarn
	}
	if len(missing) > 0 {
		r.Detail += "; " + strings.Join(missing, "; ")
		r.Fix = "install the harness or remove it from the overrides"
	}
	return r
}

// storeHarnesses lists the harnesses of every store, falling back to the
// configured ones for a store whose overrides cannot be resolved.
func storeHarnesses(cfg *config.Config) []string {
	names := cfg.Harnesses()
	for _, store := range cfg.Stores(os.Hostname) {
		if _, plans, err := planRuns(store); err == nil {
			names = append(names, runHarnesses(plans)...)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
