// Package placement decides which machine runs an issue: the daemon's own or
// one of its configured worker hosts. It reads routing labels, tracks host
// health and load, and hands out the slots the symphony loop runs in.
package placement

import (
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// The routing label namespaces. Matching is exact and case-sensitive.
const (
	// MachinePrefix pins an issue to one machine, the daemon's own or a
	// worker host, by name.
	MachinePrefix = "lambe/machine:"
	// RequiresPrefix names a capability the machine must have. An issue may
	// carry several; all must match.
	RequiresPrefix = "lambe/requires:"
	// PrefersPrefix names a capability or machine to favor. An issue may
	// carry several; they rank machines but never exclude one.
	PrefersPrefix = "lambe/prefers:"
)

// Labels returns an issue's labels, preferring the comma-separated "labels"
// metadata stamp over native tracker labels when both exist.
func Labels(issue tracker.Issue) []string {
	raw, stamped := issue.Metadata["labels"]
	if !stamped {
		return issue.Labels
	}
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

// Rules are the placement constraints carried by an issue's labels.
type Rules struct {
	// Machines are the names the issue is pinned to. Two different names
	// can never both match, so such an issue runs nowhere.
	Machines []string
	// Requires are the capabilities a machine must have.
	Requires []string
	// Prefers are the capabilities or machine names that rank machines.
	Prefers []string
}

// ParseRules extracts the placement constraints from labels.
func ParseRules(labels []string) Rules {
	var r Rules
	for _, label := range labels {
		if !strings.HasPrefix(label, "lambe/") {
			continue
		}
		switch {
		case strings.HasPrefix(label, MachinePrefix):
			if value := label[len(MachinePrefix):]; !slices.Contains(r.Machines, value) {
				r.Machines = append(r.Machines, value)
			}
		case strings.HasPrefix(label, RequiresPrefix):
			if value := label[len(RequiresPrefix):]; !slices.Contains(r.Requires, value) {
				r.Requires = append(r.Requires, value)
			}
		case strings.HasPrefix(label, PrefersPrefix):
			if value := label[len(PrefersPrefix):]; !slices.Contains(r.Prefers, value) {
				r.Prefers = append(r.Prefers, value)
			}
		}
	}
	return r
}

// Allows reports whether a machine satisfies every hard constraint.
func (r Rules) Allows(machine string, capabilities []string) bool {
	return !slices.ContainsFunc(r.Machines, func(name string) bool { return name != machine }) &&
		!slices.ContainsFunc(r.Requires, func(need string) bool { return !slices.Contains(capabilities, need) })
}

// score counts the preferences a machine matches.
func (r Rules) score(machine string, capabilities []string) int {
	n := 0
	for _, want := range r.Prefers {
		if want == machine || slices.Contains(capabilities, want) {
			n++
		}
	}
	return n
}
