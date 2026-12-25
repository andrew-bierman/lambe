package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// combinedModel is a dashboard connected to a multiplexed daemon.
func combinedModel(t *testing.T, w, h int, stores ...daemon.LiveStore) *Model {
	t.Helper()
	now := frozenClock(t)
	m := at(New("combined.json"), now)
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m.Update(snapshotMsg{alive: true, snapshot: daemon.LiveSnapshot{
		UpdatedAt: now, TickAt: now, Stores: stores,
		Runs: []daemon.LiveRun{
			{Progress: symphony.Progress{IssueID: "alpha/T-1", Title: "one", Phase: "queued"}, UpdatedAt: now},
			{Progress: symphony.Progress{IssueID: "beta/T-1", Title: "two", Phase: "running"}, UpdatedAt: now},
		},
	}})
	return m
}

func TestCombinedDashboardShowsStoreState(t *testing.T) {
	healthy := []daemon.LiveStore{{Name: "alpha", State: daemon.StoreIdle}, {Name: "beta", State: daemon.StoreActive}}
	down := daemon.LiveStore{Name: "gamma", State: daemon.StoreDown, Error: "read tracker gamma: no such\nfile\x1b[2J"}
	failing := daemon.LiveStore{Name: "delta", State: daemon.StoreFailing, Error: "bd timed out"}
	var many []daemon.LiveStore
	for i := range 100 {
		many = append(many, daemon.LiveStore{Name: fmt.Sprintf("s%03d", i), State: daemon.StoreDown, Error: "gone"})
	}
	for _, tc := range []struct {
		name   string
		stores []daemon.LiveStore
		want   []string
		absent []string
	}{
		{"healthy", healthy, []string{"● running", "2 stores"}, []string{"down", "failing", "▲"}},
		{"waiting", append(healthy, daemon.LiveStore{Name: "w", State: daemon.StoreWaiting}), []string{"3 stores · 1 waiting for a slot"}, []string{"▲"}},
		{"unavailable", append(healthy, down, failing), []string{
			"● running", "4 stores · 1 down, 1 failing", "▲ stores: 1 down, 1 failing", "gamma: read tracker gamma: no such file", "delta: bd timed out",
		}, []string{"\x1b[2J"}},
		{"many", many, []string{"100 stores · 100 down", "s000: gone", "97 more"}, []string{"s003"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := combinedModel(t, 160, 30, tc.stores...)
			fits(t, m.View(), 160, 30)
			view := plain(m.View())
			for _, want := range tc.want {
				if !strings.Contains(view, want) {
					t.Errorf("missing %q in\n%s", want, view)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(view, absent) {
					t.Errorf("unexpected %q in\n%s", absent, view)
				}
			}
		})
	}
	for _, size := range stateSizes {
		fits(t, combinedModel(t, size[0], size[1], append(healthy, down, failing)...).View(), size[0], size[1])
	}
}

// The combined dashboard has no single store to act on, so nothing in it may
// change a task.
func TestCombinedDashboardOffersNoTaskActions(t *testing.T) {
	m := combinedModel(t, 120, 30, daemon.LiveStore{Name: "alpha"}, daemon.LiveStore{Name: "beta"})
	if run, ok := m.selectedRun(); !ok || !strings.Contains(run.IssueID, "/") {
		t.Fatalf("selected run = %+v, %v", run, ok)
	}
	for _, c := range m.paletteCommands(&commandPalette{}) {
		for _, action := range []string{"Move", "Rename", "Queue", "Close", "Delete", "task-store"} {
			if strings.Contains(c.label, action) {
				t.Errorf("combined dashboard offers %q", c.label)
			}
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	if m.palette != nil {
		t.Fatal("n opened a task form with no store to receive it")
	}
	if view := plain(m.View()); !strings.Contains(view, "--store NAME") {
		t.Fatalf("n gave no way forward:\n%s", view)
	}
}

func TestCombinedDashboardFiltersByStore(t *testing.T) {
	m := combinedModel(t, 120, 30, daemon.LiveStore{Name: "alpha"}, daemon.LiveStore{Name: "beta"})
	for _, r := range "/beta" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if items := m.list.VisibleItems(); len(items) != 1 {
		t.Fatalf("filter beta matched %d rows, want 1", len(items))
	}
	if run, _ := m.selectedRun(); run.IssueID != "beta/T-1" {
		t.Fatalf("selected %q", run.IssueID)
	}
}
