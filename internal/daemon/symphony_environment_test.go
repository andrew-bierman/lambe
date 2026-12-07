package daemon

import (
	"os/exec"
	"slices"
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestSymphonyChildEnvironmentStripsTrackerCredentials(t *testing.T) {
	t.Parallel()
	wf := &symphony.Workflow{
		TrackerSecretEnv: []string{"QUEUE_TOKEN", "EMPTY_TOKEN", "ABSENT_TOKEN"},
		CodexCommand:     `[ "${QUEUE_TOKEN+x}${EMPTY_TOKEN+x}${ABSENT_TOKEN+x}" = "" ] && printf child-ran`,
	}
	command, env := symphonyChildEnvironment(wf, []string{
		"QUEUE_TOKEN=parent", "EMPTY_TOKEN=", "LAMBE_DEPTH=1", "QUEUE_TOKEN=overridden", "QUEUE_TOKEN_NOTE=kept",
	})
	if want := []string{"LAMBE_DEPTH=1", "QUEUE_TOKEN_NOTE=kept"}; !slices.Equal(env, want) {
		t.Fatal("child environment retained credentials or dropped unrelated variables")
	}
	// Simulate a login profile that re-exports a tracker credential before
	// Bash runs Lambe's generated command. Codex still receives no value.
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "export QUEUE_TOKEN=from-profile\n"+command) // #nosec G204 -- fixed fixture and generated unset guard
	cmd.Env = env
	if out, err := cmd.Output(); err != nil || string(out) != "child-ran" {
		t.Fatalf("guarded shell failed to launch the child: %v", err)
	}
	// A readonly tracker variable cannot be unset. Abort instead of
	// launching a Codex child with the credential still in its environment.
	cmd = exec.CommandContext(t.Context(), "bash", "-c", "export QUEUE_TOKEN=from-profile\nreadonly QUEUE_TOKEN\n"+command) // #nosec G204 -- fixed fixture and generated unset guard
	cmd.Env = env
	if out, err := cmd.Output(); err == nil || len(out) != 0 {
		t.Fatalf("readonly credential should stop before the child launches, got %v", err)
	}
}
