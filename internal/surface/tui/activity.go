package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/charmbracelet/lipgloss"
)

type labelCount struct {
	name  string
	count int
}

const maxActivityBreakdown = 3

func formatTopCounts(counts map[string]int) string {
	items := make([]labelCount, 0, len(counts))
	for name, n := range counts {
		items = append(items, labelCount{name: name, count: n})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].count != items[j].count {
			return items[i].count > items[j].count
		}
		return items[i].name < items[j].name
	})
	if len(items) > maxActivityBreakdown {
		items = items[:maxActivityBreakdown]
	}
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = fmt.Sprintf("%s (%d)", it.name, it.count)
	}
	return strings.Join(parts, " · ")
}

func (m *Model) renderActivity() string {
	type activityRow struct {
		label string
		count int
		style lipgloss.Style
	}
	rows := []activityRow{
		{label: "Active", style: runningStyle},
		{label: "Waiting", style: retryStyle},
		{label: "Passed", style: greenStyle},
		{label: "Failed", style: redStyle},
		{label: "Other", style: neutralStyle},
	}
	now := m.clock()
	stalled := 0
	workflows := map[string]int{}
	hosts := map[string]int{}
	count := func(run daemon.LiveRun, historical bool) {
		if !historical && stalledFor(run, m.alive, now) > 0 {
			stalled++
		}
		if wf := oneLine(run.Workflow); wf != "" {
			workflows[wf]++
		}
		if host := oneLine(run.Host); host != "" {
			hosts[host]++
		}
		switch {
		case run.Phase == "stopped: gate green":
			rows[2].count++
		case run.Phase == "stopped: gate red" || run.Phase == "stopped: gate escalation":
			rows[3].count++
		case !historical && (run.Phase == "running" || run.Phase == "gating" || run.Phase == "preparing" || run.Phase == "claiming"):
			rows[0].count++
		case !historical && (run.Phase == "retry" || run.Phase == "queued" || run.Phase == "deferred" || run.Phase == "interrupted"):
			rows[1].count++
		default:
			rows[4].count++
		}
	}
	for _, run := range m.snapshot.Runs {
		count(run, !m.alive)
	}
	for _, run := range m.snapshot.History {
		count(run, true)
	}

	width := max(1, min(56, m.width-4))
	n := max(1, rows[0].count, rows[1].count, rows[2].count, rows[3].count, rows[4].count)
	total := rows[0].count + rows[1].count + rows[2].count + rows[3].count + rows[4].count
	barWidth := max(0, width-15)
	lines := []string{headerStyle.Width(width).MaxWidth(width).Render("Run activity")}
	if total > 0 && m.height >= 10 {
		summary := []string{fmt.Sprintf("%d total", total)}
		if decided := rows[2].count + rows[3].count; decided > 0 {
			summary = append(summary, fmt.Sprintf("%d%% pass", (rows[2].count*100+decided/2)/decided))
		}
		line := " " + dimStyle.Render(strings.Join(summary, " · "))
		if stalled > 0 {
			line += dimStyle.Render(" · ") + redStyle.Bold(true).Render(fmt.Sprintf("⚠ %d stalled", stalled))
		}
		lines = append(lines, line)
	}
	for _, row := range rows {
		length := (row.count*barWidth + n - 1) / n
		bar := row.style.Render(strings.Repeat("━", length))
		lines = append(lines, fmt.Sprintf(" %-8s %4d %s", row.label, row.count, bar))
	}
	if len(workflows) > 1 && m.height >= 13 {
		lines = append(lines, " "+dimStyle.Render("Workflows: "+formatTopCounts(workflows)))
	}
	if len(hosts) > 0 && m.height >= 14 {
		lines = append(lines, " "+dimStyle.Render("Hosts: "+formatTopCounts(hosts)))
	}
	lines = append(lines, dimStyle.Render("Esc back   : commands"))
	return m.centerPanel(lines, width, m.width >= 12 && m.height >= 9)
}
