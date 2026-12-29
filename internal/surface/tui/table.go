package tui

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/list"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// Adaptive palette shared by the table, tabs and chrome.
var (
	colBorder = lipgloss.AdaptiveColor{Light: "#A7B8CA", Dark: "#425467"}
	colFaint  = lipgloss.AdaptiveColor{Light: "#4C6178", Dark: "#A8B8CC"}
	colSelBg  = lipgloss.AdaptiveColor{Light: "#DDEFFC", Dark: "#1B3047"}
	colBarBg  = lipgloss.AdaptiveColor{Light: "#EAF0F6", Dark: "#192839"}
)

// Table columns. The title column takes whatever the fixed columns leave.
const (
	phaseColWidth = 11 // fits "interrupted"
	ageColWidth   = 6
	phaseColMin   = 50 // narrower tables rely on the status glyph
	ageColMin     = 32
	rowLead       = 4
	columnGap     = "  "
)

// rowDelegate satisfies list.ItemDelegate for sizing only: the dashboard
// draws rows itself (see renderTable) so it can align columns.
type rowDelegate struct{}

func (rowDelegate) Height() int                                  { return 1 }
func (rowDelegate) Spacing() int                                 { return 0 }
func (rowDelegate) Update(tea.Msg, *list.Model) tea.Cmd          { return nil }
func (rowDelegate) Render(io.Writer, list.Model, int, list.Item) {}

// phaseWord is the short status word shown in the PHASE column.
func phaseWord(phase string, stalled bool) string {
	switch {
	case stalled:
		return "stalled"
	case phase == "stopped: gate green":
		return "passed"
	case phase == "stopped: gate red":
		return "failed"
	case phase == "stopped: gate escalation":
		return "escalated"
	case phase == daemon.PhaseClosedExternally:
		return "closed"
	case strings.HasPrefix(phase, "stopped"):
		return "stopped"
	case phase == "":
		return "unknown"
	}
	return phase
}

// ageText renders a duration as 8s, 4m, 3h or 2d.
func ageText(d time.Duration) string {
	d = max(0, d)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// countdownText is the time left until a retry wakes. Under a second it reads
// "due": ageText would truncate it to "in 0s".
func countdownText(d time.Duration) string {
	if d < time.Second {
		return "due"
	}
	return "in " + ageText(d)
}

// rowAge is the AGE column: time to retry, time since output, or since update.
func (i runItem) rowAge(now time.Time) string {
	run := i.run
	switch {
	case i.attempts > 0 && !run.UpdatedAt.IsZero():
		// History rows (only they carry an attempt count) are archived: show
		// time since the attempt ended, never a retry countdown.
		return ageText(now.Sub(run.UpdatedAt))
	case !run.WakeAt.IsZero() && i.live: // a dead daemon will not wake it
		return countdownText(run.WakeAt.Sub(now))
	case run.Phase == "ready" || run.Phase == "blocked":
		return ""
	case !i.live || strings.HasPrefix(run.Phase, "stopped"):
		if !run.UpdatedAt.IsZero() {
			return ageText(now.Sub(run.UpdatedAt))
		}
	case !run.LastOutputAt.IsZero():
		return ageText(now.Sub(run.LastOutputAt))
	}
	return ""
}

// tableCols is the resolved column geometry for one table width.
type tableCols struct {
	id, title  int
	showPhase  bool
	showAge    bool
	totalWidth int
}

func resolveCols(width, idWidth int) tableCols {
	c := tableCols{totalWidth: width, showPhase: width >= phaseColMin, showAge: width >= ageColMin}
	c.id = max(4, min(idWidth, max(8, min(width/4, 14))))
	fixed := rowLead + c.id + len(columnGap)
	if c.showPhase {
		fixed += len(columnGap) + phaseColWidth
	}
	if c.showAge {
		fixed += len(columnGap) + ageColWidth
	}
	c.title = max(1, width-fixed)
	return c
}

func (m *Model) idWidth() int {
	w := 0
	for _, it := range m.list.Items() {
		if r, ok := it.(runItem); ok {
			w = max(w, lipgloss.Width(oneLine(r.run.IssueID)))
		}
	}
	return w
}

// pad truncates s to width and right-pads (or left-pads when right) with spaces.
func pad(s string, width int, right bool) string {
	s = ansi.Truncate(s, width, "…")
	gap := strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
	if right {
		return gap + s
	}
	return s + gap
}

func (m *Model) tableHeader(c tableCols) string {
	style := lipgloss.NewStyle().Foreground(colFaint).Bold(true)
	line := strings.Repeat(" ", rowLead) + pad("ID", c.id, false) + columnGap + pad("TASK", c.title, false)
	if c.showPhase {
		line += columnGap + pad("PHASE", phaseColWidth, false)
	}
	if c.showAge {
		line += columnGap + pad("AGE", ageColWidth, true)
	}
	return style.Render(ansi.Truncate(line, c.totalWidth, ""))
}

func (m *Model) filterHeader(width int) string {
	style := lipgloss.NewStyle().Background(colBarBg).Width(width).MaxWidth(width)
	count := dimStyle.Render(fmt.Sprintf("  (%d of %d)", len(m.list.VisibleItems()), len(m.list.Items())))
	if m.list.FilterState() == list.Filtering {
		// The input pads itself to its width, so reserve room for the count on the right.
		return style.Render(ansi.Truncate(ansi.Truncate(m.list.FilterInput.View(), max(0, width-lipgloss.Width(count)), "")+count, width, ""))
	}
	text := lipgloss.NewStyle().Foreground(accentColor).Bold(true).Render("/ "+m.list.FilterValue()) +
		count + dimStyle.Render("  esc clears")
	return style.Render(ansi.Truncate(text, width, "…"))
}

func (m *Model) renderRow(item runItem, c tableCols, selected bool, now time.Time) string {
	st := func(s lipgloss.Style) lipgloss.Style {
		if selected {
			return s.Background(colSelBg)
		}
		return s
	}
	quietFor := stalledFor(item.run, item.live, now)
	icon, phaseStyle, word := presentPhase(item.run.Phase, item.live, quietFor > 0)
	space := st(lipgloss.NewStyle())
	marker := space.Render("  ")
	if selected {
		marker = st(lipgloss.NewStyle().Foreground(accentColor).Bold(true)).Render("▌ ")
	}
	title := oneLine(item.run.Title)
	if title == "" {
		title = "(untitled)"
	}
	titleStyle := valueStyle.Bold(selected)
	age := item.rowAge(now)
	ageStyle := dimStyle
	if quietFor > 0 {
		age, ageStyle = ageText(quietFor), redStyle
	}
	titleCell := m.cell(title, c.title, st(titleStyle), fTitle)
	if suffix := fmt.Sprintf(" ×%d", item.attempts); item.attempts > 1 && c.title > lipgloss.Width(suffix)+8 {
		titleCell = m.cell(title, c.title-lipgloss.Width(suffix), st(titleStyle), fTitle) + st(dimStyle).Render(suffix)
	}
	parts := []string{
		marker + st(phaseStyle).Render(icon) + space.Render(" "),
		m.cell(item.run.IssueID, c.id, st(dimStyle.Bold(selected)), fID),
		space.Render(columnGap),
		titleCell,
	}
	if c.showPhase {
		parts = append(parts, space.Render(columnGap),
			m.cell(word, phaseColWidth, st(phaseStyle.Bold(false)), fPhase))
	}
	if c.showAge {
		parts = append(parts, space.Render(columnGap), st(ageStyle).Render(pad(age, ageColWidth, true)))
	}
	return ansi.Truncate(strings.Join(parts, ""), c.totalWidth, "")
}

func (m *Model) emptyMessage() []string {
	switch {
	case m.readinessErr != nil && !m.showHistory && !m.showAttention:
		return []string{"Unable to load the task queue."}
	case m.list.FilterState() != list.Unfiltered:
		return []string{"No runs match /" + m.list.FilterValue(), "Try phase:stalled, wf:NAME or id:PREFIX. esc clears."}
	case m.showHistory:
		return []string{"No past attempts yet.", "Finished runs land here."}
	case m.showAttention:
		return []string{"Nothing needs attention.", "Retries and failures show up here."}
	case m.snapshotOnly:
		return []string{"No runs in this snapshot."}
	case m.readinessErr != nil:
		return []string{"Task queue unavailable.", "Press r to refresh."}
	case m.canQueueTask():
		return []string{"No runs yet.", "Press n to queue a task."}
	}
	return []string{"No runs yet."}
}

// renderTable draws the column header (or filter prompt) and the visible rows,
// padded to exactly height lines.
func (m *Model) renderTable(width, height int) string {
	if width < 1 || height < 1 {
		return ""
	}
	now := m.clock()
	m.filterTerms = nil
	if m.list.FilterState() != list.Unfiltered {
		m.filterTerms = parseFilter(m.list.FilterValue())
	}
	cols := resolveCols(width, m.idWidth())
	var lines []string
	if m.colHeader {
		if m.list.FilterState() != list.Unfiltered {
			lines = append(lines, m.filterHeader(width))
		} else {
			lines = append(lines, m.tableHeader(cols))
		}
	}
	items := m.list.VisibleItems()
	if len(items) == 0 {
		messages := m.emptyMessage()
		for range max(0, (height-len(lines)-len(messages))/2) {
			lines = append(lines, "")
		}
		for i, msg := range messages {
			style := dimStyle
			if i == 0 {
				style = valueStyle.Bold(true)
			}
			lines = append(lines, lipgloss.PlaceHorizontal(width, lipgloss.Center, style.Render(truncate(msg, width))))
		}
	} else {
		start, end := m.list.Paginator.GetSliceBounds(len(items))
		for i := start; i < end; i++ {
			if r, ok := items[i].(runItem); ok {
				lines = append(lines, m.renderRow(r, cols, i == m.list.Index(), now))
			}
		}
	}
	return fitLines(lines, width, height)
}

// fitLines clamps lines to height rows of exactly width columns.
func fitLines(lines []string, width, height int) string {
	if len(lines) > height {
		lines = lines[:height]
	}
	for i, l := range lines {
		l = ansi.Truncate(l, width, "")
		if w := lipgloss.Width(l); w < width {
			l += strings.Repeat(" ", width-w)
		}
		lines[i] = l
	}
	blank := strings.Repeat(" ", width)
	for len(lines) < height {
		lines = append(lines, blank)
	}
	return strings.Join(lines, "\n")
}

// viewCounts returns the number of runs in each dashboard view.
func (m *Model) viewCounts() (queue, attention, history int) {
	return len(m.runsFor(false, false)), len(m.runsFor(false, true)), len(m.runsFor(true, false))
}
