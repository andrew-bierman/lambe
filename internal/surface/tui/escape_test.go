package tui

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// TestTrackerTextCannotReachTheTerminal puts escape sequences (7-bit, 8-bit
// C1, OSC, DCS), other control characters, and bidi overrides in every text
// field, then checks that each view draws only its own colors.
func TestTrackerTextCannotReachTheTerminal(t *testing.T) {
	const evil = "a\x1b]0;pwn\x07b\x1b[2Jc\u009b31md\x1b]52;c;QQ==\x1b\\e\u202ef\u200bg\rh\x1bPq\x1b\\i\x08"
	color := regexp.MustCompile("\x1b\\[[0-9;]*m")
	now := frozenClock(t)
	run := func(id, phase string) daemon.LiveRun {
		return daemon.LiveRun{
			Progress: symphony.Progress{
				IssueID: id + evil, Title: evil, Phase: phase, Workflow: evil, Attempt: 1,
				Thread: evil, Workspace: evil, LastGate: evil,
			},
			UpdatedAt: now, LastOutputAt: now, Tail: evil + "\n\ttool started: " + evil,
		}
	}
	for _, size := range [][2]int{{1, 1}, {12, 5}, {40, 20}, {120, 40}} {
		for _, phase := range []string{"running", "blocked", evil, "stopped: " + evil} {
			m := at(New(""), now)
			m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m.Update(snapshotMsg{alive: true, snapshot: daemon.LiveSnapshot{
				UpdatedAt: now,
				Runs:      []daemon.LiveRun{run("x", phase)},
				History:   []daemon.LiveRun{run("y", phase), run("y", phase)},
				Stores:    []daemon.LiveStore{{Name: evil, State: daemon.StoreDown, Error: evil}},
			}})
			check := func(step string) {
				t.Helper()
				view := strings.ReplaceAll(color.ReplaceAllString(m.View(), ""), "\n", "")
				for _, r := range view {
					if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
						t.Fatalf("%v, phase %q, %s: view contains %q", size, phase, step, r)
					}
				}
			}
			for _, key := range []tea.KeyMsg{
				{Type: tea.KeyRunes, Runes: []rune{'1'}},
				{Type: tea.KeyRunes, Runes: []rune{'2'}},
				{Type: tea.KeyRunes, Runes: []rune{'3'}},
				{Type: tea.KeyEnter},
			} {
				m.Update(key)
				check(fmt.Sprintf("key %s", key))
			}
			m.showToast("task store: "+evil, true, false)
			check("error toast")
			m.toast.until = now.Add(-time.Second)
			m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
			check("help")
		}
	}
}
