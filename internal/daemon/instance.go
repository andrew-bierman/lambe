package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
)

// InstanceLockName derives the daemon's single-instance lock file name from
// the configuration's tracker identities. Instances driving the same trackers
// serialize against the same lock; instances with disjoint trackers run in
// parallel (each is single-instance for its own responsibility set).
//
// Empty-name fallback keeps the pre-existing machine-global default for
// configs with no trackers.
func InstanceLockName(cfg *config.Config) string {
	paths := make([]string, 0, len(cfg.Trackers))
	for _, tr := range cfg.Trackers {
		abs, err := filepath.Abs(tr.Path)
		if err != nil {
			abs = tr.Path
		}
		if tr.Type == "command" {
			sum := sha256.Sum256([]byte(abs + "\x00" + strings.Join(tr.Command, "\x00")))
			abs = "command:" + hex.EncodeToString(sum[:])
		}
		paths = append(paths, abs)
	}
	if len(paths) == 0 {
		return "lambe.lock"
	}
	sort.Strings(paths)
	sum := sha256.Sum256([]byte(strings.Join(paths, "\x00")))
	return fmt.Sprintf("lambe-%s.lock", hex.EncodeToString(sum[:6]))
}

// storeLockName names the lock of the one store cfg's daemon supervises, its
// first tracker, by resolved path. InstanceLockName hashes every tracker path
// as written, so configurations that reach one store through a symlink, or
// list it beside other trackers, get different instance locks; they agree on
// this one. For a single tracker with a plain path the two names are equal.
func storeLockName(cfg *config.Config) string {
	one := *cfg
	one.Trackers = slices.Clone(cfg.Trackers[:min(1, len(cfg.Trackers))])
	for i := range one.Trackers {
		if abs, err := filepath.Abs(one.Trackers[i].Path); err == nil {
			one.Trackers[i].Path = abs
		}
		if resolved, err := filepath.EvalSymlinks(one.Trackers[i].Path); err == nil {
			one.Trackers[i].Path = resolved
		}
	}
	return InstanceLockName(&one)
}

func sameTrackerConfig(a, b []config.Tracker) bool {
	return slices.EqualFunc(a, b, func(a, b config.Tracker) bool {
		return a.Name == b.Name && a.Type == b.Type && a.Path == b.Path &&
			a.FormulaDir == b.FormulaDir && a.WorkflowPath == b.WorkflowPath &&
			slices.Equal(a.Command, b.Command) && slices.Equal(a.Watch, b.Watch)
	})
}

// ResolveWorkflowPath defaults the WORKFLOW.md location to the primary
// tracker directory (where examples/WORKFLOWS/default.md tells operators to
// put it), falling back to the historical cwd-relative "WORKFLOW.md" when the
// tracker copy does not exist. An explicit cfg override is future work; the
// returned path is always absolute when tracker-derived.
func ResolveWorkflowPath(cfg *config.Config) string {
	if len(cfg.Trackers) == 0 {
		return "WORKFLOW.md"
	}
	candidate := filepath.Join(cfg.Trackers[0].Path, "WORKFLOW.md")
	if abs, err := filepath.Abs(candidate); err == nil {
		candidate = abs
	}
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return "WORKFLOW.md"
}
