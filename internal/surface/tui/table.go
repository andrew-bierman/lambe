package tui

import (
	"fmt"
	"io"
	"strconv"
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

// isPrintableASCII reports whether every byte in s is a single-width
// printable ASCII character (0x20..0x7E), so its terminal display width equals
// len(s) and it contains no ANSI escape sequences or multibyte runes.
func isPrintableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// ageText renders a duration as 8s, 4m, 3h or 2d.
func ageText(d time.Duration) string {
	d = max(0, d)
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + "d"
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
	items := m.list.Items()
	var head *list.Item
	if len(items) > 0 {
		head = &items[0]
	}
	if m.idWidthValid && m.idWidthLen == len(items) && m.idWidthHead == head {
		return m.idWidthCached
	}
	w := 0
	for _, it := range items {
		r, ok := it.(runItem)
		if !ok {
			continue
		}
		if isCleanOneLine(r.run.IssueID) {
			w = max(w, len(r.run.IssueID))
			continue
		}
		w = max(w, lipgloss.Width(oneLine(r.run.IssueID)))
	}
	m.idWidthValid = true
	m.idWidthLen = len(items)
	m.idWidthHead = head
	m.idWidthCached = w
	return w
}

// pad truncates s to width and right-pads (or left-pads when right) with spaces.
func pad(s string, width int, right bool) string {
	if width <= 0 {
		return ""
	}
	var w int
	if isPrintableASCII(s) && len(s) <= width {
		w = len(s)
	} else {
		s = ansi.Truncate(s, width, "…")
		w = lipgloss.Width(s)
	}
	gap := width - w
	if gap <= 0 {
		return s
	}
	spaces := strings.Repeat(" ", gap)
	if right {
		return spaces + s
	}
	return s + spaces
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
	if item.attempts > 1 {
		suffix := " ×" + strconv.Itoa(item.attempts)
		if suffixW := lipgloss.Width(suffix); c.title > suffixW+8 {
			titleCell = m.cell(title, c.title-suffixW, st(titleStyle), fTitle) + st(dimStyle).Render(suffix)
		}
	}
	gap := space.Render(columnGap)
	var row strings.Builder
	row.Grow(c.totalWidth * 2)
	row.WriteString(marker)
	row.WriteString(st(phaseStyle).Render(icon))
	row.WriteString(space.Render(" "))
	row.WriteString(m.cell(item.run.IssueID, c.id, st(dimStyle.Bold(selected)), fID))
	row.WriteString(gap)
	row.WriteString(titleCell)
	if c.showPhase {
		row.WriteString(gap)
		row.WriteString(m.cell(word, phaseColWidth, st(phaseStyle.Bold(false)), fPhase))
	}
	if c.showAge {
		row.WriteString(gap)
		row.WriteString(st(ageStyle).Render(pad(age, ageColWidth, true)))
	}
	return ansi.Truncate(row.String(), c.totalWidth, "")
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
	if width <= 0 || height <= 0 {
		return ""
	}
	if len(lines) > height {
		lines = lines[:height]
	}
	blank := strings.Repeat(" ", width)
	var b strings.Builder
	b.Grow(height * (width + 1))
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		if l == "" {
			b.WriteString(blank)
			continue
		}
		if isPrintableASCII(l) {
			if len(l) > width {
				l = l[:width]
			}
			b.WriteString(l)
			if len(l) < width {
				b.WriteString(blank[:width-len(l)])
			}
			continue
		}
		l = ansi.Truncate(l, width, "")
		b.WriteString(l)
		if w := lipgloss.Width(l); w < width {
			b.WriteString(blank[:width-w])
		}
	}
	for i := len(lines); i < height; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(blank)
	}
	return b.String()
}

// viewCounts returns the number of runs in each dashboard view without
// allocating intermediate view slices.
func (m *Model) viewCounts() (queue, attention, history int) {
	stall := time.Duration(0) // a stopped daemon's rows are history, never stalled
	if m.alive {
		stall = stallAfter
	}
	now := m.clock()
	queue = len(m.snapshot.Runs)
	var seen map[string]struct{}
	if len(m.upcoming) > 0 {
		seen = make(map[string]struct{}, len(m.snapshot.Runs))
	}
	for _, run := range m.snapshot.Runs {
		if seen != nil {
			seen[run.IssueID] = struct{}{}
		}
		if _, ok := daemon.NeedsAttention(run, now, stall); ok {
			attention++
		}
	}
	for _, run := range m.upcoming {
		if _, dup := seen[run.IssueID]; dup {
			continue
		}
		queue++
		if run.Phase == "blocked" {
			attention++
		}
	}
	m.ensureHistoryCache()
	return queue, attention, len(m.historyHeads)
}
