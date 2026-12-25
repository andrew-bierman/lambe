package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake Claude Code and a fake agy each take a task through its gate. The
// first turn claims to be finished without doing the work, so the gate rejects
// it. The retry must continue the same conversation, survive a tool that is
// quiet for several silence windows, and close the issue.
func TestE2EStreamCLIsFinishGatedTask(t *testing.T) {
	for _, driver := range []string{"claude", "agy"} {
		t.Run(driver, func(t *testing.T) {
			t.Parallel()
			rig := newHarnessRig(t, func() string {
				return fmt.Sprintf(`harness: fake
harnesses:
  - name: fake
    driver: %s
    command: [%q, %s]
`, driver, cliBin, driver)
			}, "test -f done.txt", "LAMBE_FAKE_E2E=1", "LAMBE_FAKE_QUIET=3500ms")
			daemonCmd := rig.start("only")
			rig.waitClosed(300 * time.Second)
			stopDaemon(t, daemonCmd)

			raw, err := os.ReadFile(filepath.Join(rig.root, "fake", "spawns.log"))
			if err != nil {
				t.Fatal(err)
			}
			var sessions []string
			for line := range strings.Lines(string(raw)) {
				fields := strings.Fields(line)
				if len(fields) != 3 {
					t.Fatalf("prompt without a conversation: %q", line)
				}
				sessions = append(sessions, fields[2])
			}
			if len(sessions) != 2 || sessions[0] != sessions[1] {
				t.Fatalf("want a rejected turn and its retry in one conversation, got %q\n%s", sessions, rig.logText())
			}
			if strings.Contains(rig.logText(), "watchdog") {
				t.Fatalf("watchdog fired on a healthy quiet tool:\n%s", rig.logText())
			}
			pids, _ := rig.spawns()
			if last := pids[len(pids)-1]; pidAlive(last) {
				t.Fatalf("agent %d outlived the daemon", last)
			}
			attempts, err := rig.local.Attempts(t.Context(), rig.issueID)
			if err != nil || len(attempts) == 0 {
				t.Fatalf("no attempt recorded: %+v err=%v", attempts, err)
			}
		})
	}
}
