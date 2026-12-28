package main

import (
	"fmt"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
)

// checkStores runs check for every store. With one store the results are
// returned as they are. With several, each check name becomes one line for
// the stores that pass, plus one line per distinct problem naming the stores
// that share it, so a hundred stores stay readable.
func checkStores(stores []*config.Config, check func(*config.Config) []checkResult) []checkResult {
	if len(stores) == 1 {
		return check(stores[0])
	}
	type group struct {
		result checkResult
		stores []string
	}
	var names []string
	groups := map[string][]*group{}
	for _, store := range stores {
	next:
		for _, r := range check(store) {
			if _, seen := groups[r.Name]; !seen {
				names = append(names, r.Name)
			}
			if r.Status == statusOK {
				r.Detail = "" // passing stores differ only in detail
			}
			for _, g := range groups[r.Name] {
				if g.result == r {
					g.stores = append(g.stores, store.Store)
					continue next
				}
			}
			groups[r.Name] = append(groups[r.Name], &group{r, []string{store.Store}})
		}
	}
	var rs []checkResult
	for _, name := range names {
		for _, g := range groups[name] {
			r := g.result
			switch {
			case r.Status == statusOK:
				r.Detail = fmt.Sprintf("%d of %d stores ok", len(g.stores), len(stores))
			case len(g.stores) < len(stores):
				r.Detail = daemon.NameList(g.stores) + ": " + r.Detail
			case r.Status != statusSkip:
				r.Detail = fmt.Sprintf("%d stores: %s", len(stores), r.Detail)
			}
			rs = append(rs, r)
		}
	}
	return rs
}

// usesBeads reports whether the configuration's store is read through bd.
// Command and GitHub Project stores are adapter-backed and need no Beads.
func usesBeads(cfg *config.Config) bool {
	if len(cfg.Trackers) == 0 {
		return false
	}
	switch cfg.Trackers[0].Type {
	case "command", "github-project", "github":
		return false
	default:
		return true
	}
}

// checkStoreStates reports the stores a multiplexed daemon cannot supervise
// at the moment. A daemon with a single store publishes none.
func checkStoreStates(snap daemon.LiveSnapshot) []checkResult {
	if len(snap.Stores) == 0 {
		return nil
	}
	var rs []checkResult
	supervised := 0
	for _, s := range snap.Stores {
		switch s.State {
		case daemon.StoreDown:
			rs = append(rs, checkResult{
				Name: "stores", Status: statusFail, Detail: fmt.Sprintf("%s is down: %s", s.Name, s.Error),
				Fix: "fix the cause; the daemon keeps retrying, so no restart is needed",
			})
		case daemon.StoreFailing:
			rs = append(rs, checkResult{
				Name: "stores", Status: statusWarn, Detail: fmt.Sprintf("the last scan of %s failed: %s", s.Name, s.Error),
				Fix: "check the daemon log for store " + s.Name + "; the daemon keeps retrying",
			})
		case daemon.StoreStarting, daemon.StoreIdle, daemon.StoreActive, daemon.StoreWaiting:
			supervised++
		}
	}
	ok := checkResult{Name: "stores", Status: statusOK, Detail: fmt.Sprintf("%d of %d stores supervised", supervised, len(snap.Stores))}
	if supervised == 0 {
		return rs
	}
	return append([]checkResult{ok}, rs...)
}

// openStores drops the stores a running multiplexed daemon has not opened:
// they serve no state API, and checkStoreStates already reports them.
func openStores(e doctorEnv, cfg *config.Config, stores []*config.Config) []*config.Config {
	snap, alive, err := daemon.ReadLive(daemon.LivePath(e.stateDir, cfg))
	if err != nil || !alive || len(snap.Stores) == 0 {
		return stores
	}
	closed := map[string]bool{}
	for _, s := range snap.Stores {
		closed[s.Name] = s.State == daemon.StoreDown || s.State == daemon.StoreStarting
	}
	var open []*config.Config
	for _, store := range stores {
		if !closed[store.Store] {
			open = append(open, store)
		}
	}
	return open
}
