package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestSavedSnapshotDisallowsLiveAndExternalActions(t *testing.T) {
	t.Parallel()
	snapshot := daemon.LiveSnapshot{
		UpdatedAt: time.Unix(1, 0),
		Runs: []daemon.LiveRun{{
			Progress: symphony.Progress{
				IssueID: "demo-1", Title: "\x1b]52;c;c2VjcmV0\aDemo task", Phase: "running",
				Workspace: "/tmp/pretend-project", Thread: "pretend-thread",
			},
			Tail: "Captured output\x1b[31m!\x1b[0m",
		}},
	}
	m := newSnapshotModel(snapshot, true)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	run, ok := m.selectedRun()
	if !ok || run.Title != "Demo task" || run.Tail != "Captured output!" || run.Workspace != "" || run.Thread != "" {
		t.Fatalf("unsafe snapshot selection: %+v, selected %v", run, ok)
	}
	if snapshot.Runs[0].Workspace == "" || snapshot.Runs[0].Thread == "" {
		t.Fatal("the caller's snapshot was modified")
	}
	if m.Init() != nil || m.reader != nil || !m.clock().Equal(snapshot.UpdatedAt) {
		t.Fatal("snapshot started live polling or changed its reference clock")
	}
	if palette := m.paletteCommands(&commandPalette{}); slices.ContainsFunc(palette, func(p paletteCommand) bool {
		return strings.HasPrefix(p.label, "Open ") || strings.HasPrefix(p.label, "Copy ") ||
			strings.HasPrefix(p.label, "Queue ") || strings.Contains(p.label, "session")
	}) {
		t.Errorf("external action in snapshot palette: %+v", palette)
	}
	for _, key := range []string{"o", "O", "y", "r"} {
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
		if cmd != nil {
			t.Errorf("snapshot ran a command for %q", key)
		}
	}
	view := m.View()
	if !strings.Contains(view, "snapshot") || !strings.Contains(view, "Demo task") ||
		strings.Contains(view, "pretend-project") || strings.Contains(view, "start `lambe run`") {
		t.Errorf("snapshot view confusing or unsafe:\n%s", view)
	}
}
