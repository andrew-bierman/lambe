package main

import (
	"flag"
	"fmt"
	"os"
	"slices"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/logging"
)

// storeFlagHelp is the one wording of the shared --store flag.
const storeFlagHelp = "use only this task store (a trackers name)"

// storeFlag adds the --store flag to a command.
func storeFlag(fs *flag.FlagSet) *string { return fs.String("store", "", storeFlagHelp) }

// selectStore narrows a configuration to the named store, whose identity,
// workflow and state files then match the ones its daemon uses. An empty
// name keeps the configuration as it is.
func selectStore(cfg *config.Config, name string) (*config.Config, error) {
	if name == "" {
		return cfg, nil
	}
	for _, one := range cfg.Stores(os.Hostname) {
		if len(one.Trackers) != 0 && one.Trackers[0].Name == name {
			return one, nil
		}
	}
	names := cfg.StoreNames()
	if slices.Contains(names, name) {
		return nil, usageError{fmt.Errorf("store %q is configured but not supervised; set multiplex.enable to use every tracker", name)}
	}
	if len(names) == 0 {
		return nil, usageError{fmt.Errorf("unknown store %q; no trackers are configured", name)}
	}
	return nil, usageError{fmt.Errorf("unknown store %q; configured stores: %s", name, daemon.NameList(names))}
}

// requireStore is selectStore for commands that act on exactly one store.
func requireStore(cfg *config.Config, name string) (*config.Config, error) {
	if name == "" && cfg.Multiplexed() {
		return nil, usageError{fmt.Errorf("this configuration supervises %d stores; choose one with --store NAME: %s", len(cfg.Trackers), daemon.NameList(cfg.StoreNames()))}
	}
	return selectStore(cfg, name)
}

// newMux assembles the daemon for a multiplexed configuration. The checks a
// single daemon makes before it starts run per store here, so a store that
// fails them stays down while the rest are supervised.
func newMux(cfg *config.Config, configPath string) (*daemon.Mux, error) {
	return daemon.NewMux(daemon.MuxOptions{
		Options: daemon.Options{
			Config:     cfg,
			ConfigPath: configPath,
			StateDir:   daemon.DefaultStateDir(),
			Machine:    cfg.Stores(os.Hostname)[0].Machine,
			Version:    buildVersion().Version,
			Log:        logging.Default(),
		},
		WireStore: func(store *config.Config) func(*daemon.Assembly) error {
			return daemon.DefaultWire(store, "", store.Actor)
		},
		LoadOverrides: daemon.LoadOverrides,
		Preflight: func(store *config.Config) error {
			if err := requireLocalTracker(store); err != nil {
				return err
			}
			if err := requireWorkflowFile(store.WorkflowPath); err != nil {
				return err
			}
			if err := requireGates(store); err != nil {
				return err
			}
			_, plans, err := planRuns(store)
			if err != nil {
				return err
			}
			return checkRuns(store, plans)
		},
	})
}

// requireWorkflowFile reports a missing or irregular workflow file.
func requireWorkflowFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("read %s: %w; create the agent workflow first with lambe init or pass a workflow path", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("workflow %s must be a regular file", path)
	}
	return nil
}
