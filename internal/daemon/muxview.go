package daemon

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// muxFlushInterval bounds how often the combined snapshot is rewritten.
const muxFlushInterval = time.Second

// muxStoreCache retains the prefixed runs derived from one store's latest
// snapshot so unchanged stores do not reallocate IssueIDs on every flush.
type muxStoreCache struct {
	active   []LiveRun
	finished []LiveRun
	history  []LiveRun
}

// muxView writes a multiplexed daemon's combined snapshot, at the path the
// whole configuration resolves to, so `lambe tui` and `lambe logs` read one
// file. It is derived from the stores' own views and holds no other state.
type muxView struct {
	path   string
	stores []*muxStore
	log    *slog.Logger

	mu       sync.Mutex
	dirty    map[*muxStore]bool
	snapshot LiveSnapshot

	// Single-writer fields owned by the flush goroutine (or combine caller).
	latest        map[*muxStore]LiveSnapshot
	storeCache    map[*muxStore]muxStoreCache
	mergedRuns    []LiveRun
	mergedHistory []LiveRun
	hasMerged     bool

	signal chan struct{}
	stop   chan struct{}
	done   chan struct{}
}

func newMuxView(path string, stores []*muxStore, log *slog.Logger) *muxView {
	seed := newLiveView(path, nil) // stamps this process's identity
	base := seed.snapshot
	base.Runs, base.History = nil, nil
	return &muxView{
		path: path, stores: stores, log: log, snapshot: base,
		dirty:      map[*muxStore]bool{},
		latest:     map[*muxStore]LiveSnapshot{},
		storeCache: make(map[*muxStore]muxStoreCache, len(stores)),
		signal:     make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// changed marks one store's rows for the next flush.
func (v *muxView) changed(s *muxStore) {
	v.mu.Lock()
	v.dirty[s] = true
	v.mu.Unlock()
	v.touch()
}

// tick stamps the scheduler heartbeat.
func (v *muxView) tick(now time.Time) {
	v.mu.Lock()
	v.snapshot.TickAt = now
	v.mu.Unlock()
	v.touch()
}

func (v *muxView) touch() {
	select {
	case v.signal <- struct{}{}:
	default:
	}
}

func (v *muxView) start() {
	go func() {
		defer close(v.done)
		var warned time.Time
		flush := func() {
			data, err := json.Marshal(v.combine(time.Now()))
			if err == nil {
				err = writeProjection(v.path, data)
			}
			if err != nil && time.Since(warned) > 30*time.Second {
				warned = time.Now()
				v.log.Warn("live view update failed", "error", err)
			}
		}
		for {
			select {
			case <-v.stop:
				flush()
				return
			case <-v.signal:
			}
			flush()
			pause := time.NewTimer(muxFlushInterval)
			select {
			case <-v.stop:
				pause.Stop()
				flush()
				return
			case <-pause.C:
			}
		}
	}()
}

func (v *muxView) close() {
	close(v.stop)
	<-v.done
}

// combine merges the stores' snapshots. Only stores that changed since the
// last call are copied and prefixed again; heartbeat-only ticks reuse the
// cached runs and history without re-sorting. Unfinished runs are all kept;
// finished ones and history are bounded to the newest across every store,
// which bounds the file.
func (v *muxView) combine(now time.Time) LiveSnapshot {
	v.mu.Lock()
	var dirty map[*muxStore]bool
	if len(v.dirty) > 0 {
		dirty = v.dirty
		v.dirty = map[*muxStore]bool{}
	}
	snap := v.snapshot
	v.mu.Unlock()

	if !v.hasMerged || len(dirty) > 0 {
		var activeCount, finishedCount, historyCount int
		for _, s := range v.stores {
			if !v.hasMerged || dirty[s] {
				if view := s.view(); view != nil {
					v.latest[s] = view.current()
				}
				v.storeCache[s] = buildMuxStoreCache(s.name, v.latest[s])
			}
			cached := v.storeCache[s]
			activeCount += len(cached.active)
			finishedCount += len(cached.finished)
			historyCount += len(cached.history)
		}

		finished := make([]LiveRun, 0, finishedCount)
		history := make([]LiveRun, 0, historyCount)
		runs := make([]LiveRun, 0, activeCount+min(maxLiveHistory, finishedCount))
		for _, s := range v.stores {
			cached := v.storeCache[s]
			runs = append(runs, cached.active...)
			finished = append(finished, cached.finished...)
			history = append(history, cached.history...)
		}
		v.mergedRuns = append(runs, newestRuns(finished)...)
		if len(history) > 0 {
			v.mergedHistory = newestRuns(history)
		} else {
			v.mergedHistory = nil
		}
		v.hasMerged = true
	}

	snap.UpdatedAt = now
	if len(v.mergedRuns) == 0 {
		snap.Runs = []LiveRun{}
	} else {
		snap.Runs = v.mergedRuns
	}
	snap.History = v.mergedHistory
	snap.Stores = make([]LiveStore, 0, len(v.stores))
	for _, s := range v.stores {
		status := s.status()
		status.Active = len(v.storeCache[s].active)
		snap.Stores = append(snap.Stores, status)
	}
	return snap
}

func buildMuxStoreCache(storeName string, snap LiveSnapshot) muxStoreCache {
	prefix := storeName + "/"
	var cached muxStoreCache
	if len(snap.Runs) > 0 {
		cached.active = make([]LiveRun, 0, len(snap.Runs))
		for _, run := range snap.Runs {
			run.IssueID = prefix + run.IssueID
			if strings.HasPrefix(run.Phase, "stopped:") {
				cached.finished = append(cached.finished, run)
				continue
			}
			cached.active = append(cached.active, run)
		}
	}
	if len(snap.History) > 0 {
		cached.history = make([]LiveRun, len(snap.History))
		for i, run := range snap.History {
			run.IssueID = prefix + run.IssueID
			cached.history[i] = run
		}
	}
	return cached
}

// newestRuns sorts runs newest first and keeps at most maxLiveHistory.
func newestRuns(runs []LiveRun) []LiveRun {
	slices.SortStableFunc(runs, func(a, b LiveRun) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return runs[:min(maxLiveHistory, len(runs))]
}
