package tracker

import (
	"context"
	"sync"
)

type readSnapshotKey struct{}

type readSnapshot struct {
	mu      sync.Mutex
	entries map[*GitHubProject]ghSnapshotEntry
}

type ghSnapshotEntry struct {
	gen   uint64
	items []projectItem
	meta  projectMeta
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
	if ctx == nil {
		ctx = context.Background()
	}
	if snapshotFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{
		entries: make(map[*GitHubProject]ghSnapshotEntry),
	})
}

func snapshotFromContext(ctx context.Context) *readSnapshot {
	if ctx == nil {
		return nil
	}
	snap, _ := ctx.Value(readSnapshotKey{}).(*readSnapshot)
	return snap
}

func (s *readSnapshot) get(p *GitHubProject, gen uint64) ([]projectItem, projectMeta, bool) {
	if s == nil {
		return nil, projectMeta{}, false
	}
	s.mu.Lock()
	entry, ok := s.entries[p]
	s.mu.Unlock()
	if !ok || entry.gen != gen {
		return nil, projectMeta{}, false
	}
	return cloneProjectItems(entry.items), cloneProjectMeta(entry.meta), true
}

func (s *readSnapshot) set(p *GitHubProject, gen uint64, items []projectItem, meta projectMeta) {
	if s == nil {
		return
	}
	entry := ghSnapshotEntry{
		gen:   gen,
		items: cloneProjectItems(items),
		meta:  cloneProjectMeta(meta),
	}
	s.mu.Lock()
	s.entries[p] = entry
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
