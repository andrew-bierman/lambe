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
	latest   map[*muxStore]LiveSnapshot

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
		dirty: map[*muxStore]bool{}, latest: map[*muxStore]LiveSnapshot{},
		signal: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// changed marks one store's rows for the next flush.
func (v *muxView) changed(s *muxStore) {
	v.mu.Lock()
	v.dirty[s] = true
	v.mu.Unlock()
	v.touch()
}

// tick stamps the scheduler heartbeat and how old it may become.
func (v *muxView) tick(now time.Time, limits LoopLimits) {
	v.mu.Lock()
	v.snapshot.TickAt, v.snapshot.LoopLimits = now, limits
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
// last call are copied again. Unfinished runs are all kept; finished ones and
// history are bounded to the newest across every store, which bounds the file.
func (v *muxView) combine(now time.Time) LiveSnapshot {
	v.mu.Lock()
	dirty := v.dirty
	v.dirty = map[*muxStore]bool{}
	snap := v.snapshot
	v.mu.Unlock()

	snap.UpdatedAt = now
	snap.Runs = []LiveRun{}
	var finished []LiveRun
	for _, s := range v.stores {
		if dirty[s] {
			if view := s.view(); view != nil {
				v.latest[s] = view.current()
			}
		}
		status, active := s.status(), 0
		for _, run := range v.latest[s].Runs {
			run.IssueID = s.name + "/" + run.IssueID
			if strings.HasPrefix(run.Phase, "stopped:") {
				finished = append(finished, run)
				continue
			}
			active++
			snap.Runs = append(snap.Runs, run)
		}
		for _, run := range v.latest[s].History {
			run.IssueID = s.name + "/" + run.IssueID
			snap.History = append(snap.History, run)
		}
		status.Active = active
		snap.Stores = append(snap.Stores, status)
	}
	snap.Runs = append(snap.Runs, newestRuns(finished)...)
	snap.History = newestRuns(snap.History)
	return snap
}

// newestRuns sorts runs newest first and keeps at most maxLiveHistory.
func newestRuns(runs []LiveRun) []LiveRun {
	slices.SortStableFunc(runs, func(a, b LiveRun) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return runs[:min(maxLiveHistory, len(runs))]
}
