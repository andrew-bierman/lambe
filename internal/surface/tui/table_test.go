package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestRowAgeArchivedAttempts(t *testing.T) {
	now := frozenClock(t)
	run := daemon.LiveRun{
		Progress:  symphony.Progress{IssueID: "x-1", Phase: "retry", WakeAt: now.Add(time.Minute)},
		UpdatedAt: now.Add(-15 * time.Minute),
	}
	tests := []struct {
		name string
		item runItem
		want string
	}{
		{"live retry counts down", runItem{run: run, live: true}, "in 1m"},
		{"live retry at exact wake time shows due", runItem{run: daemon.LiveRun{Progress: symphony.Progress{IssueID: "x-2", Phase: "retry", WakeAt: now}}, live: true}, "due"},
		{"live retry past wake time shows due", runItem{run: daemon.LiveRun{Progress: symphony.Progress{IssueID: "x-3", Phase: "retry", WakeAt: now.Add(-15 * time.Second)}}, live: true}, "due"},
		{"live retry under a second away shows due", runItem{run: daemon.LiveRun{Progress: symphony.Progress{IssueID: "x-4", Phase: "retry", WakeAt: now.Add(500 * time.Millisecond)}}, live: true}, "due"},
		{"archived retry shows time since update", runItem{run: run, live: true, attempts: 1}, "15m"},
		{"archived interrupted", runItem{run: daemon.LiveRun{Progress: symphony.Progress{Phase: "interrupted"}, UpdatedAt: now.Add(-3 * time.Hour)}, live: true, attempts: 2}, "3h"},
	}
	for _, tt := range tests {
		if got := tt.item.rowAge(now); got != tt.want {
			t.Errorf("%s: age %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestHostLabelIsShortName(t *testing.T) {
	if got := hostLabel(); got == "" || strings.Contains(got, ".") {
		t.Errorf("hostLabel() = %q, want a non-empty short name", got)
	}
}

// TestTableColumnsAlign checks every row (including the ×N history rows and an
// interrupted one) ends in the same AGE column and shows the full phase word.
func TestTableColumnsAlign(t *testing.T) {
	now := frozenClock(t)
	snap := demoSnapshot(now)
	snap.History = append(snap.History, daemon.LiveRun{
		Progress:  symphony.Progress{IssueID: "demo-60", Title: "Restart-interrupted job", Phase: "interrupted", Attempt: 1},
		UpdatedAt: now.Add(-7 * time.Minute),
	})
	for _, width := range []int{60, 100, 140} {
		m := at(New(""), now)
		m.Update(snapshotMsg{snapshot: snap, alive: true})
		m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
		cols := resolveCols(m.tableWidth, m.idWidth())
		var sawSuffix, sawInterrupted bool
		for _, line := range strings.Split(ansi.Strip(m.renderTable(m.tableWidth, 12)), "\n") {
			if !strings.Contains(line, "demo-") {
				continue
			}
			if w := lipgloss.Width(line); w != m.tableWidth {
				t.Fatalf("width %d: row is %d cols: %q", width, w, line)
			}
			age := strings.TrimSpace(ansi.Cut(line, m.tableWidth-ageColWidth, m.tableWidth))
			if strings.Contains(line, "retry") && strings.Contains(line, "demo-44") && age != "15m" {
				t.Errorf("width %d: archived retry age %q: %q", width, age, line)
			}
			if strings.Contains(line, "×3") {
				sawSuffix = true
				if age != "20m" {
					t.Errorf("width %d: ×3 row age shifted: %q", width, line)
				}
			}
			if strings.Contains(line, "interrupted") {
				sawInterrupted = true
				if age != "7m" {
					t.Errorf("width %d: interrupted age %q: %q", width, age, line)
				}
			}
		}
		if !sawSuffix || !sawInterrupted {
			t.Fatalf("width %d: suffix=%v interrupted=%v (cols %+v)", width, sawSuffix, sawInterrupted, cols)
		}
	}
}

func TestFitSegmentsDropsHighestRankRightmostFirst(t *testing.T) {
	segs := []fitSegment{
		{text: "core", rank: 0},
		{text: "alpha", rank: 2},
		{text: "beta", rank: 2},
		{text: "tail", rank: 1},
	}
	if got := fitSegments(segs, "  ", 100); got != "core  alpha  beta  tail" {
		t.Fatalf("wide fitSegments = %q", got)
	}
	// Tied rank 2: rightmost ("beta") drops first, leaving "core  alpha  tail" (17 cols).
	if got := fitSegments(segs, "  ", 17); got != "core  alpha  tail" {
		t.Fatalf("tied-rank drop = %q, want %q", got, "core  alpha  tail")
	}
	// Narrower drops remaining rank 2 ("alpha"), leaving "core  tail" (10 cols).
	if got := fitSegments(segs, "  ", 12); got != "core  tail" {
		t.Fatalf("second drop = %q, want %q", got, "core  tail")
	}
	// Narrower still drops rank 1 ("tail"), leaving "core".
	if got := fitSegments(segs, "  ", 6); got != "core" {
		t.Fatalf("third drop = %q, want %q", got, "core")
	}
	// Truncates final remaining segment when width is tiny.
	if got := fitSegments(segs, "  ", 3); got != "co…" {
		t.Fatalf("tiny width = %q, want %q", got, "co…")
	}
}

func TestFitBlockAndLinesASCIIAndStyledParity(t *testing.T) {
	styled := lipgloss.NewStyle().Bold(true).Render("hi")
	got := fitBlock("abcdef\n"+styled+"\n", 4, 4)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("line count = %d, want 4", len(lines))
	}
	if lines[0] != "abcd" {
		t.Fatalf("line 0 = %q, want %q", lines[0], "abcd")
	}
	if ansi.Strip(lines[1]) != "hi  " || lipgloss.Width(lines[1]) != 4 {
		t.Fatalf("line 1 = %q (width %d), want %q", lines[1], lipgloss.Width(lines[1]), "hi  ")
	}
	if lines[2] != "    " || lines[3] != "    " {
		t.Fatalf("blank lines = %q, %q", lines[2], lines[3])
	}
	if empty := fitBlock("", 3, 2); empty != "   \n   " {
		t.Fatalf("empty fitBlock = %q, want %q", empty, "   \n   ")
	}
}

func TestViewCountsAndWorkflowLabelCacheParity(t *testing.T) {
	now := frozenClock(t)
	snap := demoSnapshot(now)
	m := at(New(""), now)
	m.Update(snapshotMsg{snapshot: snap, alive: true})
	m.upcoming = []daemon.LiveRun{
		{Progress: symphony.Progress{IssueID: snap.Runs[0].IssueID, Phase: "blocked"}}, // duplicate of live run
		{Progress: symphony.Progress{IssueID: "up-ready", Phase: "ready"}},
		{Progress: symphony.Progress{IssueID: "up-blocked", Phase: "blocked"}},
	}
	q, a, h := m.viewCounts()
	wantQ, wantA, wantH := len(m.runsFor(false, false)), len(m.runsFor(false, true)), len(m.runsFor(true, false))
	if q != wantQ || a != wantA || h != wantH {
		t.Fatalf("viewCounts() = (%d,%d,%d), want (%d,%d,%d)", q, a, h, wantQ, wantA, wantH)
	}
	// Verify workflowLabel cache tracks single -> multi workflow updates cleanly.
	single := daemon.LiveSnapshot{
		UpdatedAt: now,
		Runs:      []daemon.LiveRun{{Progress: symphony.Progress{IssueID: "a", Workflow: "wf-one"}}},
	}
	m.Update(snapshotMsg{snapshot: single, alive: true})
	if got := m.workflowLabel(); got != "wf-one" {
		t.Fatalf("single workflowLabel = %q, want %q", got, "wf-one")
	}
	multi := daemon.LiveSnapshot{
		UpdatedAt: now.Add(time.Second),
		Runs: []daemon.LiveRun{
			{Progress: symphony.Progress{IssueID: "a", Workflow: "wf-one"}},
			{Progress: symphony.Progress{IssueID: "b", Workflow: "wf-two"}},
		},
	}
	m.Update(snapshotMsg{snapshot: multi, alive: true})
	if got := m.workflowLabel(); got != "2 workflows" {
		t.Fatalf("multi workflowLabel = %q, want %q", got, "2 workflows")
	}
}
