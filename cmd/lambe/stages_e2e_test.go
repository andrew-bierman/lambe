package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The real binary takes one issue through a stage graph. The fake agents skip
// the work on the first prompt they ever get, so the first stage's gate rejects
// it: nothing downstream may start until the retry of that stage passes.
func TestE2EStagesRunInDependencyOrder(t *testing.T) {
	t.Parallel()
	const workflow = `---
agent: {max_retry_backoff_ms: 200}
stages:
  - id: ship
    depends_on: [lint, docs]
    harness: fake-claude/opus
    prompt: "Ship {{ issue }}: {% for s in upstream %}{{ s.id }}={{ s.summary }} {% endfor %}"
  - id: build
    prompt: Build it.
    gates:
      checks:
        - {name: built, type: shell, command: 'echo build >> "$LAMBE_FAKE_DIR/gates.log"; test -f done.txt'}
  - {id: lint, depends_on: [build], harness: fake-agy, parallel: true, prompt: "Lint {{ upstream.build.output }}"}
  - {id: docs, depends_on: [build], harness: fake-agy, parallel: true}
---
Work on {{ issue }}`
	rig := newRig(t, rigOptions{
		harnessConfig: overrideProfiles, workflow: workflow,
		gate: "echo run >> $LAMBE_FAKE_DIR/gates.log; test -f done.txt",
		env:  []string{"LAMBE_FAKE_E2E=1", "LAMBE_FAKE_QUIET=0s"},
	})
	cmd := rig.start("only")
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, cmd)

	want := []string{"claude - -", "claude - -", "agy - -", "agy - -", "claude opus -"}
	if got := rig.fakeRecord("runs.log"); !slices.Equal(got, want) {
		t.Errorf("agent runs = %q, want %q", got, want)
	}
	if got, want := rig.fakeRecord("gates.log"), []string{"build", "build", "run"}; !slices.Equal(got, want) {
		t.Errorf("gates = %q, want %q", got, want)
	}
	var sessions []string
	for _, line := range rig.fakeRecord("spawns.log") {
		fields := strings.Fields(line)
		sessions = append(sessions, fields[len(fields)-1])
	}
	if len(sessions) == 5 {
		if sessions[0] != sessions[1] {
			t.Errorf("the retried stage lost its conversation: %q", sessions)
		}
		if slices.Sort(sessions[1:]); len(slices.Compact(sessions[1:])) != 4 {
			t.Errorf("stages shared a conversation: %q", sessions)
		}
	}
	if !strings.Contains(rig.logText(), "gate rejected the stage") {
		t.Error("the failed stage is not named in the log")
	}
	if t.Failed() {
		t.Log(rig.logText())
	}
}
