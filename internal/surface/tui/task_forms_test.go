package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestNewTaskShortcutAndHelpFollowAvailability(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		model func() *Model
		want  bool
	}{
		{"snapshot", func() *Model { return newSnapshotModel(daemon.LiveSnapshot{}, false) }, false},
		{"no backend", func() *Model { return New("live.json") }, false},
		{"queue already pending", func() *Model {
			m := New("live.json")
			m.queueTask = func(string) (string, error) { return "", nil }
			m.queuePending = true
			return m
		}, false},
		{"configured backend", func() *Model {
			m := New("live.json")
			m.queueTask = func(string) (string, error) { return "", nil }
			return m
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.model()
			if got := strings.Contains(plain(m.helpText(64)), "create a task"); got != tc.want {
				t.Errorf("new task documented: %v, want %v", got, tc.want)
			}
			m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
			if got := strings.Contains(plain(m.renderFooter()), "n new task"); got != tc.want {
				t.Errorf("new task in footer: %v, want %v", got, tc.want)
			}
			m.Update(runes("n"))
			if got := m.palette != nil && m.palette.queueForm; got != tc.want {
				t.Errorf("new task opened: %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNarrowTaskFormsRenderAfterSelectingADeepCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, want string }{
		{"Rename selected task", "Rename task"},
		{"Queue an agent task", "Queue an agent task"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			m := New("live.json")
			m.queueTask = func(string) (string, error) { return "", nil }
			m.renameTask = func(string, string) error { return nil }
			m.Update(readinessMsg{rows: []tracker.ReadinessRow{{ID: "task-1", Title: "Zebra package resolver"}}})
			m.Update(tea.WindowSizeMsg{Width: 38, Height: 8})
			m.Update(runes(":"))
			index := -1
			for i, c := range m.palette.commands {
				if c.label == tc.command {
					index = i
					break
				}
			}
			if index < 3 {
				t.Fatalf("expected deep %q command, index %d", tc.command, index)
			}
			for range index {
				m.Update(tea.KeyMsg{Type: tea.KeyDown})
			}
			m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			// Simulate a resize immediately after a command transitions to its
			// form, with a title that is not a command search match.
			if m.palette == nil {
				t.Fatal("expected a form")
			}
			m.palette.input.SetValue("Zebra package resolver")
			m.Update(tea.WindowSizeMsg{Width: 34, Height: 7})
			view := plain(m.View())
			if !strings.Contains(view, tc.want) || !strings.Contains(view, "Zebra package resolver") || !strings.Contains(view, "Esc cancel") {
				t.Errorf("form missing title, input, or cancel hint:\n%s", view)
			}
			fits(t, m.View(), 34, 7)
		})
	}
}

func TestTaskRemovalRequiresCapturedID(t *testing.T) {
	t.Parallel()
	m := New("live.json")
	var removed string
	m.taskActions = TaskActions{RemoveLabel: "Delete", Remove: func(id string) error {
		removed = id
		return nil
	}}
	m.Update(readinessMsg{rows: []tracker.ReadinessRow{{ID: "task-1"}, {ID: "task-2"}}})
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	m.Update(runes(":"))
	var remove func() tea.Cmd
	for _, command := range m.palette.commands {
		if command.label == "Delete selected task" {
			remove = command.run
			break
		}
	}
	if remove == nil {
		t.Fatal("eligible store did not expose delete")
	}
	remove()
	if !strings.Contains(plain(m.View()), "Type task-1 to confirm") {
		t.Fatal("confirmation omitted task identity")
	}
	m.palette.input.SetValue("task-2")
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil || removed != "" {
		t.Fatal("wrong confirmation was accepted")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.palette != nil || removed != "" {
		t.Fatal("cancel did not leave the task untouched")
	}
	remove()
	m.list.Select(1)
	m.palette.input.SetValue("task-1")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil || m.palette != nil {
		t.Fatal("exact confirmation did not submit once")
	}
	if result := cmd().(commandResult); result.err != nil || removed != "task-1" {
		t.Fatalf("confirmation targeted %q: %v", removed, result.err)
	}
}

func TestTaskMovePickerUsesCapturedIDAndDestination(t *testing.T) {
	t.Parallel()
	m := New("live.json")
	var applied []string
	m.taskActions.Move = func(id, workflow string) error {
		applied = []string{id, workflow}
		return nil
	}
	m.queueWorkflows = []QueueWorkflow{{Name: "build"}, {Name: "review"}}
	m.Update(readinessMsg{rows: []tracker.ReadinessRow{{ID: "task-1"}, {ID: "task-2"}}})
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	open := func() {
		t.Helper()
		m.Update(runes(":"))
		m.Update(runes("Move selected task"))
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if m.palette == nil || !strings.Contains(plain(m.View()), "Move to review") {
			t.Fatal("move did not open a destination picker")
		}
	}
	open()
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.palette != nil || applied != nil {
		t.Fatal("cancel applied a move")
	}
	open()
	m.list.Select(1)
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("destination did not submit")
	}
	if result := cmd().(commandResult); result.err != nil || len(applied) != 2 || applied[0] != "task-1" || applied[1] != "review" {
		t.Fatalf("move applied %q: %v", applied, result.err)
	}
}
