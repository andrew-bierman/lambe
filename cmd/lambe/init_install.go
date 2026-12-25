package main

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// harnessInstalls maps the choices of `lambe init` to one command that
// installs the executable Lambe launches, taken from each project's own docs.
var harnessInstalls = map[string]string{
	"pi":               "npm install -g @earendil-works/pi-coding-agent",
	"claude":           "curl -fsSL https://claude.ai/install.sh | bash",
	"agy":              "curl -fsSL https://antigravity.google/cli/install.sh | bash",
	"codex":            "npm install -g @agentclientprotocol/codex-acp",
	"codex-app-server": "npm install -g @openai/codex",
	"opencode":         "npm install -g opencode-ai",
	"gemini":           "npm install -g @google/gemini-cli",
}

const beadsInstall = "curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash"

// installStep returns the next step for an executable that cannot be found,
// or "" when it is there. Without a known install command it says what to fix.
func installStep(executable, install, otherwise string) string {
	if _, err := exec.LookPath(executable); err == nil {
		return ""
	}
	if install == "" {
		return fmt.Sprintf("%s was not found; %s", executable, otherwise)
	}
	return fmt.Sprintf("%s   # %s was not found on PATH", install, executable)
}

// starterOverrides is the overrides.yaml written on request. Every setting is
// commented out, so writing it changes nothing. The suggested fallbacks are
// the other harnesses found on this machine.
func starterOverrides(harness string, detected []string) string {
	var fallbacks []string
	for _, name := range detected {
		// Named ACP agents need a harness profile before a chain can use them.
		if firstClass := slices.Contains([]string{"pi", "codex", "codex-app-server", "claude", "agy"}, name); firstClass && name != harness {
			fallbacks = append(fallbacks, name)
		}
	}
	if len(fallbacks) == 0 {
		fallbacks = slices.DeleteFunc([]string{"claude", "agy", "pi"}, func(name string) bool { return name == harness })
	}
	return fmt.Sprintf(`# Personal run settings for every Lambe project on this machine. They outrank
# WORKFLOW.md and apply from the next claim, without a restart.
# https://github.com/andrew-bierman/lambe/blob/master/docs/OVERRIDES.md

# global:
#   harness: %s
#   fallback_harness: [%s]   # tried in order at a provider limit
#   supervisor:
#     turn_timeout: 2h

# projects:
#   my-repo:                 # the task-store directory's name or path
#     max_turns: 10
#     env:
#       LOG_LEVEL: debug
`, harness, strings.Join(fallbacks, ", "))
}
