package daemon

import (
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

// symphonyChildEnvironment strips declared tracker secrets after applying
// harness overrides. Remove them again after bash runs its login scripts.
func symphonyChildEnvironment(wf *symphony.Workflow, env []string) (command string, childEnv []string) {
	if len(wf.TrackerSecretEnv) == 0 {
		return wf.CodexCommand, env
	}
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.Contains(wf.TrackerSecretEnv, name) {
			filtered = append(filtered, entry)
		}
	}
	return "builtin unset -v -- " + strings.Join(wf.TrackerSecretEnv, " ") + " || exit 1\n" + wf.CodexCommand, filtered
}
