package daemon

import (
	"slices"
	"time"
)

// PhaseClosedExternally is the stop phase of a run whose issue was closed
// outside lambe (a person, another machine) before the daemon finished it.
// It is neutral, not a failure.
const PhaseClosedExternally = "stopped: closed externally"

// legacyPhaseRecoveredClosed is the phase older daemons persisted for the
// same condition; reads map it to PhaseClosedExternally.
const legacyPhaseRecoveredClosed = "stopped: recovered closed issue"

// canonicalPhase maps legacy phase spellings to their current name.
func canonicalPhase(phase string) string {
	if phase == legacyPhaseRecoveredClosed {
		return PhaseClosedExternally
	}
	return phase
}

// AttemptKey is what grouping needs to know about one history entry.
type AttemptKey struct {
	Issue   string
	Attempt int
	Phase   string
	At      time.Time
}

// GroupHistory partitions history entries into one group per issue, the
// single grouping shared by the TUI and the state API. Each group lists its
// attempts newest first, one entry per attempt number, and its first entry is
// the headline: the highest attempt, never a restart-interrupted one when a
// non-interrupted attempt at the same or a later number exists. An
// interrupted entry loses to a non-interrupted one of the same attempt
// number (as does a row with no phase), so a restart's leftover row never
// shadows the real outcome. Groups
// are ordered by their headline's time, newest first.
func GroupHistory[T any](items []T, key func(T) AttemptKey) [][]T {
	if len(items) == 0 {
		return [][]T{}
	}
	type keyed struct {
		item T
		key  AttemptKey
	}
	byIssue := make(map[string][]keyed)
	var order []string
	for _, it := range items {
		k := key(it)
		if _, ok := byIssue[k.Issue]; !ok {
			order = append(order, k.Issue)
		}
		byIssue[k.Issue] = append(byIssue[k.Issue], keyed{item: it, key: k})
	}
	type keyedGroup struct {
		items []T
		at    time.Time
	}
	keyedGroups := make([]keyedGroup, 0, len(order))
	for _, issue := range order {
		group := byIssue[issue]
		slices.SortStableFunc(group, func(a, b keyed) int {
			if a.key.Attempt != b.key.Attempt {
				return b.key.Attempt - a.key.Attempt
			}
			if ia, ib := weakPhase(a.key.Phase), weakPhase(b.key.Phase); ia != ib {
				if ia {
					return 1
				}
				return -1
			}
			return b.key.At.Compare(a.key.At)
		})
		// One entry per attempt number: the first of each run of equals is
		// the best by the order above.
		group = slices.CompactFunc(group, func(a, b keyed) bool { return a.key.Attempt == b.key.Attempt })
		out := make([]T, len(group))
		for i, g := range group {
			out[i] = g.item
		}
		keyedGroups = append(keyedGroups, keyedGroup{items: out, at: group[0].key.At})
	}
	slices.SortStableFunc(keyedGroups, func(a, b keyedGroup) int { return b.at.Compare(a.at) })
	groups := make([][]T, len(keyedGroups))
	for i, g := range keyedGroups {
		groups[i] = g.items
	}
	return groups
}

// weakPhase marks records that lose to a real outcome for the same attempt: a
// restart-interrupted row, or a registry row that carries no operator phase.
func weakPhase(phase string) bool { return phase == "" || phase == "interrupted" }
