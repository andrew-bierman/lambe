package tracker

import (
	"context"
	"strings"
	"sync"
)

type readSnapshotKey struct{}

type readSnapshot struct {
	mu      sync.Mutex
	cleared bool
	// polling lets polls reuse a tracker's recent board; set at creation.
	polling bool
	entries map[*GitHubProject]*ghSnapshotEntry
}

type ghSnapshotEntry struct {
	gen       uint64
	items     []projectItem
	meta      projectMeta
	byPrimary map[string]int
	bySession map[string]int
}

func (e *ghSnapshotEntry) findItem(id string) *projectItem {
	id = strings.TrimSpace(id)
	if id == "" || e == nil {
		return nil
	}
	if idx, ok := e.byPrimary[id]; ok {
		return &e.items[idx]
	}
	if idx, ok := e.bySession[id]; ok {
		return &e.items[idx]
	}
	return nil
}

// WithReadSnapshot attaches a per-operation read snapshot scope to ctx.
// Multi-query read passes over remote boards (such as morning status reports,
// queue readiness projections, and orphan scans) reuse a single board fetch
// across every read-only query sharing this context instead of re-paginating
// the entire GitHub Project board for each filter.
//
// Calling WithReadSnapshot on a context that already carries a snapshot
// returns ctx unchanged so nested helpers share the outer pass's snapshot.
// Every write through GitHubProject bypasses the snapshot to read fresh
// state and increments the tracker's write generation, immediately
// invalidating all in-flight snapshots for that tracker.
func WithReadSnapshot(ctx context.Context) context.Context {
	wrapped, _ := WithReadSnapshotScope(ctx)
	return wrapped
}

// WithReadSnapshotScope attaches a per-operation read snapshot scope to ctx
// and returns a release function that drops cached board entries once the
// pass finishes. If ctx already carries an active snapshot, ctx is returned
// unchanged with a no-op release so the outer scope controls its lifetime.
func WithReadSnapshotScope(ctx context.Context) (context.Context, func()) {
	return withSnapshotScope(ctx, false)
}

// WithPollingSnapshotScope is WithReadSnapshotScope for a periodic pass that
// looks for work. A board read that took seconds may also serve the polls that
// follow it, for up to three times its duration and at most two minutes, and
// polls pause while GitHub refuses reads for its rate limit. Lookups by issue
// ID and every write still read their items as they are now. After a write
// through the tracker, polls read the written items again before reusing.
func WithPollingSnapshotScope(ctx context.Context) (context.Context, func()) {
	return withSnapshotScope(ctx, true)
}

func withSnapshotScope(ctx context.Context, polling bool) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	if existing := snapshotFromContext(ctx); existing != nil && !existing.isCleared() {
		return ctx, func() {}
	}
	snap := &readSnapshot{
		polling: polling,
		entries: make(map[*GitHubProject]*ghSnapshotEntry),
	}
	return context.WithValue(ctx, readSnapshotKey{}, snap), snap.clear
}

// WithoutReadSnapshot detaches any enclosing read snapshot from ctx so
// long-lived background workers spawned during a tick never read from or
// populate the tick's snapshot.
func WithoutReadSnapshot(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if snapshotFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, readSnapshotKey{}, (*readSnapshot)(nil))
}

func snapshotFromContext(ctx context.Context) *readSnapshot {
	if ctx == nil {
		return nil
	}
	snap, _ := ctx.Value(readSnapshotKey{}).(*readSnapshot)
	return snap
}

// allowsReuse reports whether polls sharing s may see an earlier pass's board.
func (s *readSnapshot) allowsReuse() bool {
	return s != nil && s.polling && !s.isCleared()
}

func (s *readSnapshot) isCleared() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	cleared := s.cleared
	s.mu.Unlock()
	return cleared
}

func (s *readSnapshot) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cleared = true
	s.entries = nil
	s.mu.Unlock()
}

// getEntry returns the immutable cached snapshot entry for p when its write
// generation still matches. Callers must treat the returned items and meta as
// read-only.
func (s *readSnapshot) getEntry(p *GitHubProject, gen uint64) (*ghSnapshotEntry, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	if s.cleared {
		s.mu.Unlock()
		return nil, false
	}
	entry, ok := s.entries[p]
	s.mu.Unlock()
	if !ok || entry == nil || entry.gen != gen {
		return nil, false
	}
	return entry, true
}

// newSnapshotEntry copies and indexes one board read.
func newSnapshotEntry(p *GitHubProject, gen uint64, items []projectItem, meta projectMeta) *ghSnapshotEntry {
	cloned := cloneProjectItems(items)
	byPrimary := make(map[string]int, len(cloned)*2)
	bySession := make(map[string]int, len(cloned))
	addIfAbsent := func(m map[string]int, key string, idx int) {
		if key == "" {
			return
		}
		if _, exists := m[key]; !exists {
			m[key] = idx
		}
	}
	for i := range cloned {
		item := &cloned[i]
		addIfAbsent(byPrimary, p.trackerID(*item), i)
		addIfAbsent(byPrimary, item.NodeID, i)
		addIfAbsent(byPrimary, item.Meta[ghMetaEnsureKey], i)
		addIfAbsent(bySession, item.Meta[ghMetaAttemptSession], i)
		addIfAbsent(bySession, item.Meta["lambe_session"], i)
	}
	return &ghSnapshotEntry{
		gen:       gen,
		items:     cloned,
		meta:      cloneProjectMeta(meta),
		byPrimary: byPrimary,
		bySession: bySession,
	}
}

func (s *readSnapshot) set(p *GitHubProject, entry *ghSnapshotEntry) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.cleared {
		s.entries[p] = entry
	}
	s.mu.Unlock()
}

func cloneProjectItems(items []projectItem) []projectItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]projectItem, len(items))
	for i, item := range items {
		item.Meta = cloneMeta(item.Meta)
		if item.Labels != nil {
			item.Labels = append([]string(nil), item.Labels...)
		}
		if item.Assignees != nil {
			item.Assignees = append([]string(nil), item.Assignees...)
		}
		out[i] = item
	}
	return out
}

func cloneProjectMeta(meta projectMeta) projectMeta {
	out := meta
	if meta.Options != nil {
		out.Options = append([]projectOption(nil), meta.Options...)
	}
	if meta.OptionsSet != nil {
		out.OptionsSet = make(map[string]string, len(meta.OptionsSet))
		for k, v := range meta.OptionsSet {
			out.OptionsSet[k] = v
		}
	}
	return out
}
