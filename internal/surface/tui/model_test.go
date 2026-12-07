package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/list"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func testSnapshot() daemon.LiveSnapshot {
	return daemon.LiveSnapshot{
		Identity:  "lambe@test",
		UpdatedAt: time.Now(),
		Runs: []daemon.LiveRun{
			{Progress: symphony.Progress{IssueID: "ac-1", Title: "first issue", Phase: "running", Attempt: 1}},
			{Progress: symphony.Progress{IssueID: "ac-2", Title: "second issue", Phase: "stopped: gate red"}},
			{Progress: symphony.Progress{IssueID: "ac-3", Title: "third issue", Phase: "retry"}},
		},
	}
}

// detailVisible reports whether the preview pane is on screen: beside or
// below the list, or drilled into on a narrow window.
func detailVisible(m *Model) bool { return m.split || m.stacked || m.focus == focusDetail }

func newSized(t *testing.T) *Model {
	t.Helper()
	m := New("/tmp/live.json")
	model, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return model.(*Model)
}

func withSnapshot(t *testing.T, m *Model) *Model {
	t.Helper()
	model, _ := m.Update(snapshotMsg{snapshot: testSnapshot(), alive: true})
	return model.(*Model)
}

func TestNew(t *testing.T) {
	m := New("/tmp/live.json")
	if m.path != "/tmp/live.json" {
		t.Fatalf("path = %q", m.path)
	}
	if !m.loading {
		t.Fatal("new model should be loading")
	}
}

func TestWindowSizeSetsLayout(t *testing.T) {
	m := newSized(t)
	if m.width != 120 || m.height != 30 {
		t.Fatalf("dimensions = %dx%d", m.width, m.height)
	}
	if m.detail.Width <= 0 || m.detail.Height <= 0 {
		t.Fatalf("detail viewport not sized: %dx%d", m.detail.Width, m.detail.Height)
	}
}

func TestSnapshotPopulatesList(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	if len(m.list.Items()) != 3 {
		t.Fatalf("items = %d, want 3", len(m.list.Items()))
	}
	if m.selectedID != "ac-1" {
		t.Fatalf("selectedID = %q, want ac-1", m.selectedID)
	}
	if !m.alive {
		t.Fatal("alive should be true")
	}
	if m.loading {
		t.Fatal("loading should be false")
	}
}

func TestNavigationMovesSelection(t *testing.T) {
	m := withSnapshot(t, newSized(t))

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = model.(*Model)
	if m.selectedID != "ac-2" {
		t.Fatalf("selectedID = %q, want ac-2 after down", m.selectedID)
	}

	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = model.(*Model)
	if m.selectedID != "ac-3" {
		t.Fatalf("selectedID = %q, want ac-3", m.selectedID)
	}

	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = model.(*Model)
	if m.selectedID != "ac-2" {
		t.Fatalf("selectedID = %q, want ac-2 after up", m.selectedID)
	}
}

func TestSelectionPreservedAcrossSnapshots(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = model.(*Model)
	if m.selectedID != "ac-2" {
		t.Fatalf("selectedID = %q", m.selectedID)
	}

	model, _ = m.Update(snapshotMsg{snapshot: testSnapshot(), alive: true})
	m = model.(*Model)
	if m.selectedID != "ac-2" {
		t.Fatalf("selectedID = %q after refresh, want ac-2", m.selectedID)
	}
}

func TestFilteredSelectionSurvivesSnapshots(t *testing.T) {
	snapshot := testSnapshot()
	snapshot.Runs[1].Title = "matching second issue"
	snapshot.Runs[2].Title = "matching third issue"
	m := newSized(t)
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("matching")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.selectedID != "ac-3" {
		m.Update(tea.KeyMsg{Type: tea.KeyUp})
	}
	if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-3" {
		t.Fatalf("expected ac-3 before refresh, got %q (%v)", run.IssueID, ok)
	}

	snapshot.Runs[2].Tail = "fresh output"
	for range 2 {
		_, refresh := m.Update(snapshotMsg{snapshot: snapshot, alive: true})
		if refresh != nil {
			m.Update(refresh())
		}
		if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-3" || run.Tail != "fresh output" {
			t.Fatalf("expected refreshed ac-3, got %q with output %q (%v)", run.IssueID, run.Tail, ok)
		}
	}
	snapshot.Runs = snapshot.Runs[:2]
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-2" || m.selectedID != "ac-2" {
		t.Fatalf("expected remaining match ac-2 after removal, got %q (%v)", run.IssueID, ok)
	}
}

func TestFilterIgnoresOutOfOrderResults(t *testing.T) {
	m := newSized(t)
	snapshot := testSnapshot()
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	_, older := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("second")})
	m.Update(tea.KeyMsg{Type: tea.KeyHome})
	m.Update(tea.KeyMsg{Type: tea.KeyDelete})
	if value, pos := m.list.FilterInput.Value(), m.list.FilterInput.Position(); value != "econd" || pos != 0 {
		t.Fatalf("middle edit left filter %q at cursor %d, want econd at cursor 0", value, pos)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	_, newer := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("third")})
	if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-3" {
		t.Fatalf("expected current query to match immediately, got %q (%v)", run.IssueID, ok)
	}

	snapshot.Runs[2].Tail = "fresh output"
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	for i, pending := range []tea.Cmd{newer, older} {
		result := pending()
		if batch, ok := result.(tea.BatchMsg); ok {
			for _, cmd := range batch {
				if matches, ok := cmd().(list.FilterMatchesMsg); ok {
					result = matches
					break
				}
			}
		}
		matches, ok := result.(list.FilterMatchesMsg)
		if !ok {
			t.Fatalf("expected an asynchronous filter result, got %T", result)
		}
		probe, _ := m.list.Update(matches)
		want := []string{"ac-3", "ac-2"}[i]
		if visible := probe.VisibleItems(); len(visible) != 1 || visible[0].(runItem).run.IssueID != want {
			t.Fatalf("queued filter lost its original query, want %q, got %v", want, visible)
		}
		m.Update(result)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-3" || run.Tail != "fresh output" {
		t.Fatalf("expected current query and fresh output, got %q with output %q (%v)", run.IssueID, run.Tail, ok)
	}
}

func TestResizeKeepsFollowingOutput(t *testing.T) {
	snapshot := testSnapshot()
	snapshot.Runs[0].Tail = strings.Repeat("a line of output with several words written by the agent\n", 30) + "latest output"
	m := newSized(t)
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m.Update(tea.WindowSizeMsg{Width: 34, Height: 14})
	if !m.detail.AtBottom() || !strings.Contains(m.detail.View(), "latest output") {
		t.Fatalf("resize lost the end of the output:\n%s", m.detail.View())
	}
}

func TestTabTogglesFocus(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	if m.focus != focusList {
		t.Fatal("default focus should be list")
	}
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = model.(*Model)
	if m.focus != focusDetail {
		t.Fatal("tab should focus detail")
	}
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = model.(*Model)
	if m.focus != focusList {
		t.Fatal("tab should focus list again")
	}
}

func TestQuitKey(t *testing.T) {
	m := newSized(t)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Fatal("q should return a quit command")
	}
}

func TestViewContainsExpectedContent(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	view := m.View()
	for _, want := range []string{"running", "ac-1", "first issue"} { // run data, not chrome text
		if !strings.Contains(view, want) {
			t.Fatalf("view missing %q:\n%s", want, view)
		}
	}
}

func TestNarrowViewSwitchesPanesAndShowsFilter(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 14})
	if detailVisible(m) || m.focus != focusList {
		t.Fatalf("narrow window should show only the run picker: focus=%v", m.focus)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if !detailVisible(m) || m.selectedID != "ac-2" || strings.Contains(m.View(), "first issue") {
		t.Fatalf("expected details for the selected run, focus=%v selected=%q", m.focus, m.selectedID)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if !m.list.SettingFilter() || m.list.FilterValue() != "a" || detailVisible(m) {
		t.Fatalf("filter input must take the narrow window: filtering=%v focus=%v", m.list.SettingFilter(), m.focus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})

	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	if !m.split || !detailVisible(m) {
		t.Fatal("expected split layout after resizing")
	}
}

func TestNarrowEnterAndEscapeSwitchPanes(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 14})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !detailVisible(m) || m.selectedID != "ac-2" {
		t.Fatalf("expected selected run details after enter: focus=%v selected=%q", m.focus, m.selectedID)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if detailVisible(m) {
		t.Fatal("expected run picker after escape")
	}
}

func TestNarrowDetailKeysLeaveHiddenListSelectionAlone(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 9})
	m.Update(snapshotMsg{snapshot: manyRunsSnapshot(12), alive: true})
	m.list.Select(0)
	m.syncSelection()
	first := m.selectedID
	if m.list.Paginator.TotalPages < 2 {
		t.Fatal("test needs multiple pages of runs")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if m.focus != focusDetail || m.selectedID != first {
		t.Fatalf("detail navigation moved focus to %v and selection to %q", m.focus, m.selectedID)
	}
}

func TestResizeRevealsFilterWhileDetailHasFocus(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 14})

	if !m.list.SettingFilter() || detailVisible(m) {
		t.Fatalf("expected filter to stay visible after resizing: filtering=%v focus=%v", m.list.SettingFilter(), m.focus)
	}
}

func TestNarrowFocusChangesFitWindow(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	const height = 14
	for width := 33; width <= 35; width++ {
		m.Update(tea.KeyMsg{Type: tea.KeyTab})
		m.Update(tea.WindowSizeMsg{Width: width, Height: height})
		for _, input := range []tea.KeyMsg{
			{Type: tea.KeyTab},
			{Type: tea.KeyTab},
			{Type: tea.KeyRunes, Runes: []rune{'/'}},
		} {
			m.Update(input)
			if w, h := lipgloss.Size(m.View()); w > width || h > height {
				t.Fatalf("view after %q measures %dx%d, window is %dx%d", input, w, h, width, height)
			}
		}
		m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	}
}

func TestViewFitsWindow(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"wide", 120, 30},
		{"narrow", 36, 14},
		{"short", 24, 5},
		{"tiny", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New("/tmp/live.json")
			m.Update(tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
			assertFits := func() {
				t.Helper()
				if w, h := lipgloss.Size(m.View()); w > tc.w || h > tc.h {
					t.Fatalf("view measures %dx%d, window is %dx%d:\n%s", w, h, tc.w, tc.h, m.View())
				}
			}
			assertFits()
			withSnapshot(t, m)
			assertFits()
			m.Update(tea.KeyMsg{Type: tea.KeyTab})
			assertFits()
			m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
			assertFits()
		})
	}
}

func TestNarrowDetailWrapsUnicodeOutput(t *testing.T) {
	run := daemon.LiveRun{
		Progress: symphony.Progress{Title: "狭い画面で情報を確認する", Workspace: "/tmp/workspace"},
		Tail:     strings.Repeat("長", 24) + "-end",
	}
	const width = 20
	content := detailContent(run, true, width)
	if got := lipgloss.Width(content); got > width {
		t.Fatalf("content width = %d, want <= %d:\n%s", got, width, content)
	}
	for _, want := range []string{"Workspace:", "-end"} {
		if !strings.Contains(content, want) {
			t.Fatalf("detail content missing %q:\n%s", want, content)
		}
	}
}

func TestDetailContent(t *testing.T) {
	run := daemon.LiveRun{
		Progress: symphony.Progress{
			IssueID:   "ac-1",
			Title:     "test issue",
			Phase:     "running",
			Attempt:   2,
			Turn:      3,
			Thread:    "thread-1",
			Workspace: "/tmp/ws",
		},
		Tail: "agent output\nmore output",
	}
	content := detailContent(run, true, 80)
	for _, want := range []string{"ac-1", "test issue", "running", "2", "3", "thread-1", "/tmp/ws", "agent output"} {
		if !strings.Contains(content, want) {
			t.Fatalf("detail content missing %q:\n%s", want, content)
		}
	}
}

func TestPhasePresentation(t *testing.T) {
	cases := []struct {
		phase    string
		wantIcon string
	}{
		{"running", "▶"},
		{"gating", "◉"},
		{"stopped: gate green", "✔"},
		{"stopped: gate red", "✘"},
		{"retry", "↻"},
		{"unknown", "○"},
	}
	for _, tc := range cases {
		icon, _ := phasePresentation(tc.phase)
		if icon != tc.wantIcon {
			t.Errorf("phase %q icon = %q, want %q", tc.phase, icon, tc.wantIcon)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncate("hello world", 6); got != "hello…" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncate("x", 0); got != "" {
		t.Fatalf("truncate = %q", got)
	}
}

func TestFilterLifecycle(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 14})
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m = model.(*Model)
	for _, r := range "ac-2" {
		model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = model.(*Model)
	}
	if m.list.FilterState() != list.Filtering {
		t.Fatalf("filter state = %v, want Filtering", m.list.FilterState())
	}
	if got := m.list.FilterInput.Value(); got != "ac-2" {
		t.Fatalf("filter input = %q, want ac-2", got)
	}
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = model.(*Model)
	if m.list.FilterState() != list.FilterApplied || m.focus != focusList {
		t.Fatalf("enter should apply the filter and keep the run picker visible, got filter %v and focus %v", m.list.FilterState(), m.focus)
	}
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = model.(*Model)
	if m.list.FilterState() != list.Unfiltered {
		t.Fatalf("filter state = %v, want Unfiltered", m.list.FilterState())
	}
}

func TestEmptySnapshotShowsPlaceholder(t *testing.T) {
	m := New("/tmp/live.json")
	model, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	model, _ = model.Update(snapshotMsg{snapshot: daemon.LiveSnapshot{UpdatedAt: time.Now()}, alive: false})
	m = model.(*Model)
	if got := len(m.list.Items()); got != 0 {
		t.Fatalf("items = %d, want 0", got)
	}
	if _, ok := m.selectedRun(); ok || m.health(time.Now()).kind != healthStopped {
		t.Fatalf("empty stopped daemon: selected run present or health = %v", m.health(time.Now()).kind)
	}
}

func TestDashboardShowsActivityAndResumeShortcut(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	for _, want := range []string{"1 active", "1 waiting", "enter open"} {
		if view := m.View(); !strings.Contains(view, want) {
			t.Fatalf("dashboard missing %q:\n%s", want, view)
		}
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	for _, want := range []string{"following", "G latest", "esc back"} {
		if view := m.View(); !strings.Contains(view, want) {
			t.Fatalf("detail missing %q:\n%s", want, view)
		}
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.focus != focusList || m.selectedID != "ac-1" {
		t.Fatalf("back lost run selection: focus %v, run %q", m.focus, m.selectedID)
	}
}

func TestInspectorKeepsRunVisibleDuringScrollback(t *testing.T) {
	m := newSized(t)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
	snapshot := testSnapshot()
	snapshot.Runs[0].Tail = strings.Repeat("agent output\n", 40)
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyPgUp})

	view := m.View()
	lines := strings.Split(view, "\n")
	previewTop := m.previewBox.y + 1 // skip the top frame
	if len(lines) != 12 || !strings.Contains(lines[previewTop], "ac-1") ||
		!strings.Contains(lines[previewTop+1], "first issue") || !strings.Contains(lines[previewTop+2], "agent output") {
		t.Fatalf("expected pinned run identity above transcript:\n%s", view)
	}
}

func TestHistorySelectionSurvivesNewerAttempts(t *testing.T) {
	m := newSized(t)
	now := time.Now()
	snapshot := daemon.LiveSnapshot{
		UpdatedAt: now,
		History: []daemon.LiveRun{
			{Progress: symphony.Progress{IssueID: "ac-1", Attempt: 2}, UpdatedAt: now, Tail: "second output"},
			{Progress: symphony.Progress{IssueID: "ac-1", Attempt: 1}, UpdatedAt: now.Add(-time.Minute), Tail: "first output"},
		},
	}
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	if run, ok := m.selectedRun(); !ok || run.Attempt != 2 || len(m.list.Items()) != 1 {
		t.Fatalf("history should be one row headlining attempt 2: %+v, %d rows", run, len(m.list.Items()))
	}
	snapshot.History = append([]daemon.LiveRun{
		{Progress: symphony.Progress{IssueID: "ac-1", Attempt: 3}, UpdatedAt: now.Add(time.Minute), Tail: "third output"},
	}, snapshot.History...)
	m.Update(snapshotMsg{snapshot: snapshot, alive: true})
	if run, ok := m.selectedRun(); !ok || run.IssueID != "ac-1" || run.Attempt != 3 || m.list.Items()[0].(runItem).attempts != 3 {
		t.Fatalf("history should follow the issue to its newest attempt: %+v", run)
	}
}

func TestCommandPaletteExecutesFilteredCommandAfterResize(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("history")})
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 12})
	view := m.View()
	if !strings.Contains(view, "Show attempt history") || strings.Contains(view, "Show run queue") {
		t.Fatalf("unexpected palette matches:\n%s", view)
	}
	if w, h := lipgloss.Size(view); w > 36 || h > 12 {
		t.Fatalf("palette exceeds terminal: %dx%d", w, h)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.palette != nil || !m.showHistory {
		t.Fatal("Enter did not open history and close the palette")
	}
}

func TestQueueCommandSubmitsOnlyAfterConfirmation(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	var submitted string
	m.queueTask = func(title string) (string, error) {
		submitted = title
		return "ac-42", nil
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("agent task")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("  Confirmed task  ")})
	if submitted != "" {
		t.Fatal("typing submitted a task")
	}
	_, submit := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if submit == nil {
		t.Fatal("confirmation did not return a submit command")
	}
	m.Update(submit())
	if submitted != "Confirmed task" || !strings.Contains(m.View(), "Queued ac-42") {
		t.Fatalf("missing task confirmation: %q\n%s", submitted, m.View())
	}
}

func TestActivityLongestBarStaysOnItsLabelRow(t *testing.T) {
	m := newSized(t)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 15})
	m.Update(snapshotMsg{snapshot: demoSnapshot(time.Now()), alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("activity")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	view := m.View()
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "Active") && strings.Contains(line, "━") {
			return
		}
	}
	t.Fatalf("activity chart wrapped the active bar:\n%s", view)
}

func TestPhoneWidthKeepsCoreControlsVisible(t *testing.T) {
	for _, width := range []int{28, 32, 40} {
		m := newSized(t)
		m.Update(tea.WindowSizeMsg{Width: width, Height: 12})
		m.Update(snapshotMsg{snapshot: demoSnapshot(time.Now()), alive: true})
		view := m.View()
		for _, want := range []string{"2▶ 1↻", "demo-43", ": cmd", "?"} {
			if !strings.Contains(view, want) {
				t.Fatalf("%d columns missing %q:\n%s", width, want, view)
			}
		}
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		view = m.View()
		if !strings.Contains(view, "esc back") || !strings.Contains(view, "demo-42") {
			t.Fatalf("%d columns hid inspector controls or run identity:\n%s", width, view)
		}
	}
}

func TestTranscriptCollapsesOnlyConsecutiveDuplicateStarts(t *testing.T) {
	input := "tool started: read\ntool started: read\ntool finished: read (error=false)\ntool started: read\ntool finished: read (error=true)\nFinal answer"
	got := formatTranscript(input)
	for _, want := range []string{"› read", "✓ read", "✕ read", "Final answer"} {
		if !strings.Contains(got, want) {
			t.Fatalf("transcript missing %q: %s", want, got)
		}
	}
	if strings.Count(got, "› read") != 2 {
		t.Fatalf("expected distinct starts to survive: %s", got)
	}
}

func TestAttentionFiltersAndReturnsToQueue(t *testing.T) {
	m := newSized(t)
	m.Update(snapshotMsg{snapshot: demoSnapshot(time.Now()), alive: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if len(m.list.Items()) != 3 || !strings.Contains(m.View(), "Attention") {
		t.Fatalf("expected the stalled run, retry and failed gate:\n%s", m.View())
	}
	if run, ok := m.selectedRun(); !ok || run.IssueID != "demo-43" || !strings.Contains(m.View(), "silent 6m") {
		t.Fatalf("expected the stalled run first, got %+v:\n%s", run, m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if run, ok := m.selectedRun(); !ok || run.Phase != "retry" {
		t.Fatalf("expected retry selected, got %+v", run)
	}
	m.Update(tea.WindowSizeMsg{Width: 32, Height: 14})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.View(), "Last gate rejection") {
		t.Fatalf("resize hid the retry reason:\n%s", m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if len(m.list.Items()) != 5 {
		t.Fatal("return did not restore the queue")
	}
}

func TestQueuePaletteUsesOnlySelectedWorkflow(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	selected := ""
	for _, name := range []string{"Repo", "Fleet"} {
		m.queueWorkflows = append(m.queueWorkflows, QueueWorkflow{
			Name: name,
			Queue: func(title string) (string, error) {
				selected = name + ":" + title
				return "ac-42", nil
			},
		})
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Fleet")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Check this PR")})
	_, enqueue := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if enqueue == nil || selected != "" {
		t.Fatal("queue should submit through a command only after confirmation")
	}
	m.Update(enqueue())
	if selected != "Fleet:Check this PR" {
		t.Fatalf("selected %q", selected)
	}
}

func TestDashboardTabShortcuts(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	for _, want := range []string{"1 Queue", "2 Attention", "3 History"} {
		if !strings.Contains(m.View(), want) {
			t.Fatalf("missing tab %q", want)
		}
	}
	for _, tc := range []struct {
		key       rune
		attention bool
		history   bool
	}{
		{'2', true, false},
		{'3', false, true},
		{'1', false, false},
	} {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{tc.key}})
		if m.showAttention != tc.attention || m.showHistory != tc.history {
			t.Fatalf("shortcut %q chose the wrong view", tc.key)
		}
	}
}

func TestWideLayoutPrioritizesRunList(t *testing.T) {
	m := newSized(t)
	for _, width := range []int{100, 120, 160} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		if m.list.Width() <= m.detail.Width || m.detail.Width < 32 {
			t.Fatalf("%d columns: queue width %d, inspector width %d", width, m.list.Width(), m.detail.Width)
		}
	}
}

func TestStackedInspectorResizesAndRoutesWheel(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 24})
	if !m.stacked || m.detail.Height >= m.list.Height() {
		t.Fatalf("expected a smaller inspector below the list, got %d and %d rows", m.detail.Height, m.list.Height())
	}
	if w, h := lipgloss.Size(m.View()); w > 60 || h > 24 {
		t.Fatalf("stacked view measures %dx%d", w, h)
	}
	selected := m.list.Index()
	m.Update(tea.MouseMsg{X: m.previewBox.x + 2, Y: m.previewBox.y + 2, Button: tea.MouseButtonWheelDown})
	if m.list.Index() != selected {
		t.Fatal("scrolling the lower pane moved the list selection")
	}
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	if m.stacked {
		t.Fatal("short terminal should show one pane at a time")
	}
}

func TestReadinessViewsKeepHistorySeparate(t *testing.T) {
	m := withSnapshot(t, newSized(t))
	m.Update(readinessMsg{rows: []tracker.ReadinessRow{
		{ID: "ac-1", Title: "Already running"},
		{ID: "ac-4", Title: "Queued next"},
		{ID: "ac-5", Title: "Waiting for input", Blocked: true, Reason: "Dependency open"},
	}})
	if runs := m.visibleRuns(); len(runs) != 5 || runs[3].Phase != "ready" || runs[4].Phase != "blocked" {
		t.Fatalf("queue: %+v", runs)
	}
	m.setQueueView(false, true)
	if runs := m.visibleRuns(); len(runs) != 3 || runs[2].IssueID != "ac-5" {
		t.Fatalf("attention: %+v", runs)
	}
	m.setHistory(true)
	for _, run := range m.visibleRuns() {
		if run.IssueID == "ac-4" || run.IssueID == "ac-5" {
			t.Fatalf("upcoming work leaked into history: %+v", run)
		}
	}
}

func TestHistoryGroupsAttemptsPerIssue(t *testing.T) {
	m := demoModel(frozenClock(t))
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	rows := map[string]runItem{}
	for _, it := range m.list.Items() {
		r := it.(runItem)
		if _, dup := rows[r.run.IssueID]; dup {
			t.Fatalf("issue %s listed twice in history", r.run.IssueID)
		}
		rows[r.run.IssueID] = r
	}
	if got := rows["demo-41"]; got.run.Phase != "stopped: gate green" || got.attempts != 3 {
		t.Fatalf("demo-41 row = %q ×%d, want passed ×3 (interrupted attempts must not headline)", got.run.Phase, got.attempts)
	}
	for m.selectedID != "demo-41" {
		before := m.selectedID
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
		if m.selectedID == before {
			t.Fatal("demo-41 not reachable in history")
		}
	}
	view := plain(m.View())
	if !strings.Contains(view, "×3") || !strings.Contains(view, "3 attempts") {
		t.Fatalf("grouped row or attempt list missing:\n%s", view)
	}
}

func TestClosedExternallyIsNeutral(t *testing.T) {
	icon, style := phasePresentation(daemon.PhaseClosedExternally)
	if icon == "✘" || style.GetForeground() == redStyle.GetForeground() {
		t.Fatalf("closed externally must not look like a failure: %q", icon)
	}
	if got := phaseWord(daemon.PhaseClosedExternally, false); got != "closed" {
		t.Fatalf("phase word = %q", got)
	}
}
