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

func TestPadASCIIAndStyled(t *testing.T) {
	tests := []struct {
		name  string
		s     string
		width int
		right bool
		want  string
	}{
		{"ascii short", "ab", 4, false, "ab  "},
		{"ascii short right", "ab", 4, true, "  ab"},
		{"ascii exact", "abcd", 4, false, "abcd"},
		{"ascii too long", "abcdef", 4, false, "abc…"},
		{"zero width", "ab", 0, false, ""},
		{"negative width", "ab", -1, false, ""},
		{"unicode short", "hé", 4, false, "hé  "},
		{"unicode too long", "héllo", 3, false, "hé…"},
	}
	for _, tt := range tests {
		if got := pad(tt.s, tt.width, tt.right); got != tt.want {
			t.Errorf("%s: pad(%q,%d,%v) = %q, want %q", tt.name, tt.s, tt.width, tt.right, got, tt.want)
		}
	}
	// Styled input: visible width is what counts, escapes must survive.
	styled := lipgloss.NewStyle().Bold(true).Render("hi")
	if got := pad(styled, 4, false); ansi.Strip(got) != "hi  " || lipgloss.Width(got) != 4 {
		t.Errorf("styled pad = %q (width %d), want visible %q", got, lipgloss.Width(got), "hi  ")
	}
}

func TestFitLinesASCIIAndStyled(t *testing.T) {
	got := fitLines([]string{"abcdef", "hi", ""}, 4, 3)
	if got != "abcd\nhi  \n    " {
		t.Fatalf("fitLines = %q, want %q", got, "abcd\nhi  \n    ")
	}
	// Height clamp: extra lines dropped, missing lines blank-padded.
	if got := fitLines([]string{"a", "b", "c"}, 2, 2); got != "a \nb " {
		t.Fatalf("clamped fitLines = %q", got)
	}
	if got := fitLines(nil, 3, 2); got != "   \n   " {
		t.Fatalf("empty fitLines = %q", got)
	}
	styled := lipgloss.NewStyle().Bold(true).Render("hi")
	if got := fitLines([]string{styled}, 4, 1); ansi.Strip(got) != "hi  " || lipgloss.Width(got) != 4 {
		t.Fatalf("styled fitLines = %q (width %d)", got, lipgloss.Width(got))
	}
	if got := fitLines([]string{"x"}, 0, 1); got != "" {
		t.Fatalf("zero-width fitLines = %q", got)
	}
}

func TestCellASCIIFastPathAndExactFill(t *testing.T) {
	m := at(New(""), frozenClock(t))
	base := lipgloss.NewStyle()
	// No filter terms: ASCII text is padded without re-parsing.
	if got := m.cell("abc", 6, base, fID); ansi.Strip(got) != "abc   " || lipgloss.Width(got) != 6 {
		t.Fatalf("cell ascii = %q (width %d)", got, lipgloss.Width(got))
	}
	// Exact fill: no trailing gap render, visible output is just the text.
	if got := m.cell("abcd", 4, base, fID); ansi.Strip(got) != "abcd" || lipgloss.Width(got) != 4 {
		t.Fatalf("cell exact fill = %q (width %d)", got, lipgloss.Width(got))
	}
	// Over-long ASCII truncates with an ellipsis.
	if got := m.cell("abcdef", 4, base, fID); ansi.Strip(got) != "abc…" {
		t.Fatalf("cell truncate = %q", got)
	}
	// With a matching filter term, the hit is highlighted and width still holds.
	m.filterTerms = parseFilter("abc")
	if got := m.cell("abcdef", 6, base, fTitle); ansi.Strip(got) != "abcdef" || lipgloss.Width(got) != 6 {
		t.Fatalf("cell highlighted = %q (width %d)", got, lipgloss.Width(got))
	}
	// Exact fill with a filter term: no gap, still highlighted.
	if got := m.cell("abcd", 4, base, fTitle); ansi.Strip(got) != "abcd" || lipgloss.Width(got) != 4 {
		t.Fatalf("cell exact-fill highlighted = %q (width %d)", got, lipgloss.Width(got))
	}
	// Non-ASCII text takes the width-aware path.
	if got := m.cell("héllo", 4, base, fTitle); lipgloss.Width(got) != 4 {
		t.Fatalf("cell unicode width = %d, want 4: %q", lipgloss.Width(got), got)
	}
}

func TestIDWidthCacheInvalidatesOnSetRuns(t *testing.T) {
	now := frozenClock(t)
	m := at(New(""), now)
	m.setRuns([]daemon.LiveRun{{Progress: symphony.Progress{IssueID: "a-1"}}})
	if got := m.idWidth(); got != 3 {
		t.Fatalf("idWidth short = %d, want 3", got)
	}
	// Same length, different head: cache must not serve the stale width.
	m.setRuns([]daemon.LiveRun{{Progress: symphony.Progress{IssueID: "longer-id-1"}}})
	if got := m.idWidth(); got != len("longer-id-1") {
		t.Fatalf("idWidth after setRuns = %d, want %d", got, len("longer-id-1"))
	}
	// Shrinking back must also recompute (not stick on the long value).
	m.setRuns([]daemon.LiveRun{{Progress: symphony.Progress{IssueID: "b-2"}}})
	if got := m.idWidth(); got != 3 {
		t.Fatalf("idWidth shrunk = %d, want 3", got)
	}
	// Empty list: width 0, and a following non-empty list recomputes.
	m.setRuns(nil)
	if got := m.idWidth(); got != 0 {
		t.Fatalf("idWidth empty = %d, want 0", got)
	}
	m.setRuns([]daemon.LiveRun{{Progress: symphony.Progress{IssueID: "x-12345"}}})
	if got := m.idWidth(); got != len("x-12345") {
		t.Fatalf("idWidth after empty = %d, want %d", got, len("x-12345"))
	}
}

func TestWorkflowLabelSameLengthDifferentContent(t *testing.T) {
	now := frozenClock(t)
	m := at(New(""), now)
	send := func(wf string) string {
		m.Update(snapshotMsg{snapshot: daemon.LiveSnapshot{
			UpdatedAt: now,
			Runs:      []daemon.LiveRun{{Progress: symphony.Progress{IssueID: "a", Workflow: wf}}},
		}, alive: true})
		return m.workflowLabel()
	}
	if got := send("wf-one"); got != "wf-one" {
		t.Fatalf("first label = %q", got)
	}
	// Same length (1 run), different workflow: must not serve the cached label.
	if got := send("wf-two"); got != "wf-two" {
		t.Fatalf("same-length label = %q, want %q", got, "wf-two")
	}
	if got := send("wf-two"); got != "wf-two" {
		t.Fatalf("repeat label = %q", got)
	}
	if got := send(""); got != "" {
		t.Fatalf("empty workflow label = %q, want empty", got)
	}
}
