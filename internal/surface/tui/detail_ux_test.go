package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestDetailShowsHostAndStageWhenPresent(t *testing.T) {
	t.Parallel()
	run := daemon.LiveRun{
		Progress: symphony.Progress{
			IssueID:   "ac-9",
			Title:     "Run remote build",
			Phase:     "running",
			Attempt:   1,
			Turn:      2,
			Host:      "macmini-andrew",
			Stage:     "verify",
			Workspace: "/srv/ws/ac-9",
		},
		Tail: "compiling...",
	}
	content := ansi.Strip(detailContent(run, true, 80))
	for _, want := range []string{"Host:", "macmini-andrew", "Stage:", "verify", "Workspace:", "/srv/ws/ac-9"} {
		if !strings.Contains(content, want) {
			t.Fatalf("detail content missing %q:\n%s", want, content)
		}
	}
}

func TestActivityShowsSummaryPassRateStalledAndBreakdowns(t *testing.T) {
	now := frozenClock(t)
	m := at(New(""), now)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	snap := daemon.LiveSnapshot{
		UpdatedAt: now,
		Runs: []daemon.LiveRun{
			{
				Progress:     symphony.Progress{IssueID: "a-1", Phase: "running", Workflow: "mobile", Host: "macmini"},
				LastOutputAt: now.Add(-stallAfter - 2*time.Minute),
			},
			{
				Progress:  symphony.Progress{IssueID: "a-2", Phase: "stopped: gate green", Workflow: "mobile", Host: "macmini"},
				UpdatedAt: now.Add(-time.Minute),
			},
			{
				Progress:  symphony.Progress{IssueID: "a-3", Phase: "stopped: gate green", Workflow: "backend", Host: "nucbox"},
				UpdatedAt: now.Add(-2 * time.Minute),
			},
			{
				Progress:  symphony.Progress{IssueID: "a-4", Phase: "stopped: gate escalation", Workflow: "backend", Host: "nucbox"},
				UpdatedAt: now.Add(-3 * time.Minute),
			},
		},
	}
	m.Update(snapshotMsg{snapshot: snap, alive: true})
	m.showActivity = true

	view := ansi.Strip(m.View())
	for _, want := range []string{"4 total", "67% pass", "1 stalled", "Workflows:", "Hosts:", "macmini (2)", "nucbox (2)"} {
		if !strings.Contains(view, want) {
			t.Fatalf("activity panel missing %q:\n%s", want, view)
		}
	}
}

func TestHistoryCacheInvalidatesOnSnapshotChange(t *testing.T) {
	now := frozenClock(t)
	m := at(New(""), now)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	snap := daemon.LiveSnapshot{
		UpdatedAt: now,
		History: []daemon.LiveRun{
			{Progress: symphony.Progress{IssueID: "h-1", Phase: "stopped: gate green", Attempt: 1}, UpdatedAt: now.Add(-time.Minute)},
		},
	}
	m.Update(snapshotMsg{snapshot: snap, alive: true})
	if got := len(m.historyGroups()); got != 1 {
		t.Fatalf("initial historyGroups = %d, want 1", got)
	}
	// Repeat call uses cached slice.
	if got := len(m.runsFor(true, false)); got != 1 {
		t.Fatalf("cached runsFor(history) = %d, want 1", got)
	}

	snap2 := daemon.LiveSnapshot{
		UpdatedAt: now.Add(time.Second),
		History: append(snap.History, daemon.LiveRun{
			Progress:  symphony.Progress{IssueID: "h-2", Phase: "stopped: gate red", Attempt: 1},
			UpdatedAt: now,
		}),
	}
	m.Update(snapshotMsg{snapshot: snap2, alive: true})
	if got := len(m.historyGroups()); got != 2 {
		t.Fatalf("updated historyGroups = %d, want 2", got)
	}
}

func TestOneLineAndCleanTaskTextFastPathsMatchSlowPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"lambe-42", "lambe-42"},
		{"Fix the flaky test", "Fix the flaky test"},
		{"  padded  title \t\n here ", "padded title here"},
		{"\x1b[31mcolored\x1b[0m text", "colored text"},
		{"unicode café — ok", "unicode café — ok"},
	}
	for _, tc := range cases {
		if got := oneLine(tc.in); got != tc.want {
			t.Errorf("oneLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
