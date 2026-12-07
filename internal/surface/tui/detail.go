package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

func (m *Model) refreshDetail(follow bool) {
	run, ok := m.selectedRun()
	if !ok {
		text := "Agent output appears here when a run starts."
		if m.snapshotOnly {
			text = "Select a run to inspect its captured output."
		}
		m.detail.SetContent(wrapDetail(dimStyle.Render(text), max(1, m.detail.Width)))
		return
	}
	content := detailBody(run, m.alive, m.detail.Width, m.pins)
	if m.showHistory {
		for _, g := range m.historyGroups() {
			if g[0].IssueID == run.IssueID && len(g) > 1 {
				content = attemptList(g, m.clock(), m.detail.Width) + "\n\n" + content
			}
		}
	}
	if run.Thread != "" && run.Thread == m.agentSession.thread {
		info := m.agentSession.details
		if m.agentSession.err != nil {
			info = "Agent session · " + cleanTaskText(m.agentSession.err.Error())
		}
		content = wrapDetail(cleanTaskText(info), max(1, m.detail.Width)) + "\n\n" + content
	}
	m.detail.SetContent(content)
	if follow {
		m.detail.GotoBottom()
	} else {
		m.detail.SetYOffset(m.detail.YOffset)
	}
}

func detailContent(run daemon.LiveRun, live bool, width int) string {
	return detailBody(run, live, width, 0)
}

// detailBody formats a run for the preview. The pane pins the title (pins >= 1)
// and an attempt/turn/workflow line (pins >= 2), so the body leaves those out.
// live says whether the daemon is running; a stopped daemon's active phases are drawn dim and parenthesised, as in the list.
func detailBody(run daemon.LiveRun, live bool, width, pins int) string {
	if width < 1 {
		width = 80
	}
	if run.Phase == "ready" || run.Phase == "blocked" {
		text := strings.TrimSpace(cleanTaskText(run.Tail))
		if text == "" {
			text = "Waiting for an agent."
			if run.Phase == "blocked" {
				text = "No blocker details from the task store."
			}
			text = dimStyle.Render(text)
		}
		if pins == 0 {
			return detailTitle(run.Title, width) + "\n\n" + wrapDetail(text, width)
		}
		return wrapDetail(text, width)
	}
	var sections []string

	if pins == 0 {
		sections = append(sections, detailTitle(run.Title, width))
	}

	if gate := strings.TrimSpace(cleanTaskText(run.LastGate)); gate != "" {
		sections = append(sections, retryStyle.Bold(true).Render(truncate("Last gate rejection", width))+"\n"+wrapDetail(gate, width))
	}

	var left []detailField
	if pins < 2 {
		left = []detailField{
			{"Issue:", oneLine(run.IssueID)},
			{"Phase:", phaseLabelFor(run.Phase, live)},
			{"Attempt:", fmt.Sprintf("%d", run.Attempt)},
			{"Turn:", fmt.Sprintf("%d", run.Turn)},
		}
		if run.Workflow != "" {
			left = append(left, detailField{"Workflow:", oneLine(run.Workflow)})
		}
	}
	if run.Thread != "" && pins < 2 {
		left = append(left, detailField{"Thread:", oneLine(run.Thread)})
	}

	var right []detailField
	if run.Workspace != "" {
		right = append(right, detailField{"Workspace:", oneLine(run.Workspace)})
	}
	if !run.WakeAt.IsZero() {
		right = append(right, detailField{"Wake at:", run.WakeAt.Format(time.RFC3339)})
	}

	if len(left)+len(right) > 0 {
		if width >= 72 && len(left) > 0 && len(right) > 0 {
			leftWidth := width / 2
			sections = append(sections, lipgloss.JoinHorizontal(lipgloss.Top,
				detailFields(left, leftWidth), "   ", detailFields(right, width-leftWidth-3)))
		} else {
			sections = append(sections, detailFields(append(left, right...), width))
		}
	}

	sections = append(sections, sectionRule("Agent output", width)+"\n"+wrapDetail(formatTranscript(run.Tail), width))
	return strings.Join(sections, "\n\n")
}

func detailTitle(title string, width int) string {
	title = oneLine(title)
	if title == "" {
		title = "(untitled)"
	}
	return valueStyle.Bold(true).Render(truncate(title, width))
}

type detailField struct{ label, value string }

func detailFields(fields []detailField, width int) string {
	labelWidth := min(12, width/2)
	rows := make([]string, 0, len(fields))
	for _, field := range fields {
		rows = append(rows, labelStyle.Render(pad(field.label, labelWidth, false))+
			valueStyle.Render(truncate(field.value, width-labelWidth)))
	}
	return strings.Join(rows, "\n")
}

func wrapDetail(text string, width int) string {
	lines := strings.Split(ansi.Wrap(text, width, ""), "\n")
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "")
	}
	return strings.Join(lines, "\n")
}

// attemptList renders a history group's attempts, newest first.
func attemptList(group []daemon.LiveRun, now time.Time, width int) string {
	lines := []string{valueStyle.Bold(true).Render(truncate(fmt.Sprintf("%d attempts", len(group)), width))}
	for _, r := range group {
		icon, style := phasePresentation(r.Phase)
		age := ""
		if !r.UpdatedAt.IsZero() {
			age = "  " + dimStyle.Render(ageText(now.Sub(r.UpdatedAt))+" ago")
		}
		row := fmt.Sprintf("%s #%d  %s%s", style.Render(icon), r.Attempt, style.Render(oneLine(phaseWord(r.Phase, false))), age)
		lines = append(lines, truncate(row, width))
	}
	return strings.Join(lines, "\n")
}

// sectionRule aligns a section title with its content and closes the line with a quiet rule.
func sectionRule(label string, width int) string {
	head := valueStyle.Bold(true).Render(truncate(label, width))
	gap := width - lipgloss.Width(head)
	if gap < 3 {
		return head
	}
	return head + dimStyle.Render("  "+strings.Repeat("─", gap-2))
}

func formatTranscript(tail string) string {
	text := strings.Trim(cleanTaskText(strings.ReplaceAll(tail, "\t", "    ")), "\n")
	if strings.TrimSpace(text) == "" {
		return dimStyle.Render("Waiting for agent output.")
	}
	var lines []string
	previousStart := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "tool started: ") {
			if line == previousStart {
				continue
			}
			previousStart = line
			line = gatingStyle.Render("›") + " " + strings.TrimPrefix(line, "tool started: ")
		} else {
			previousStart = ""
			if tool, ok := strings.CutPrefix(line, "tool finished: "); ok {
				switch {
				case strings.HasSuffix(tool, " (error=true)"):
					line = redStyle.Render("✕") + " " + strings.TrimSuffix(tool, " (error=true)")
				case strings.HasSuffix(tool, " (error=false)"):
					line = dimStyle.Render("✓ " + strings.TrimSuffix(tool, " (error=false)"))
				}
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
