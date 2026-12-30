package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

const (
	// Split wide windows side by side. Stack moderate widths only when each
	// pane can show a useful amount of its content.
	splitWidth    = 100
	stackedWidth  = 36
	previewMinRow = 14
	paneGap       = 1
)

// paneBox is the outer rectangle, including the border and interior padding.
type paneBox struct{ x, y, width, height int }

func (b paneBox) framed() bool { return b.width >= 6 && b.height >= 3 }

func (b paneBox) contentSize() (width, height int) {
	if b.framed() {
		return b.width - 4, b.height - 2 // one border and one padding column on either side
	}
	return b.width, b.height
}

func (b paneBox) contains(x, y int) bool {
	return x >= b.x && x < b.x+b.width && y >= b.y && y < b.y+b.height
}

func (b paneBox) render(content string, focused bool) string {
	width, height := b.contentSize()
	content = fitBlock(content, width, height)
	if !b.framed() {
		return content
	}
	border := colBorder
	if focused {
		border = accentColor
	}
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(border).
		Padding(0, 1).Width(b.width - 2).Height(height).Render(content)
}

// fitBlock clamps every line with terminal-display width, then pads the
// rectangle. It preserves styled text without letting a wide rune wrap.
func fitBlock(content string, width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	lines := strings.SplitN(content, "\n", height+1)
	for i := range min(len(lines), height) {
		lines[i] = ansi.Truncate(lines[i], width, "")
	}
	return fitLines(lines, width, height)
}

// layout sizes the pane rectangles from the current WindowSizeMsg.
func (m *Model) layout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	m.bannerH = 0
	if m.bannerWanted() {
		m.bannerH = 1
	}
	m.tabsH = 0
	if m.height >= 7 {
		m.tabsH = 1
	}
	top := 1 + m.bannerH + m.tabsH
	m.bodyH = max(0, m.height-top-1) // top and bottom each occupy exactly one row
	m.split = m.width >= splitWidth
	m.stacked = !m.split && m.width >= stackedWidth && m.bodyH >= previewMinRow

	m.tableBox = paneBox{y: top, width: m.width, height: m.bodyH}
	m.previewBox = m.tableBox
	switch {
	case m.split:
		m.previewBox.width = max(36, m.width*2/5)
		m.tableBox.width = m.width - m.previewBox.width - paneGap
		m.previewBox.x = m.tableBox.width + paneGap
	case m.stacked:
		available := m.bodyH - paneGap
		m.tableBox.height = (available*3 + 4) / 5
		m.previewBox.height = available - m.tableBox.height
		m.previewBox.y = top + m.tableBox.height + paneGap
	}

	tableWidth, listHeight := m.tableBox.contentSize()
	previewWidth, detailHeight := m.previewBox.contentSize()
	m.tableWidth, m.previewWidth = tableWidth, previewWidth
	m.colHeader = listHeight >= 4
	if m.colHeader {
		listHeight--
	}
	m.previewHeader = detailHeight >= 3
	if m.previewHeader {
		detailHeight--
	}
	// Pin the run title and its metadata when doing so leaves space for output.
	m.pins = 0
	switch {
	case !m.previewHeader:
	case detailHeight >= 14:
		m.pins = 2
	case detailHeight >= 5:
		m.pins = 1
	}
	m.list.SetSize(max(1, tableWidth), max(1, listHeight))
	m.detail.Width = max(1, previewWidth)
	m.detail.Height = max(1, detailHeight-m.pins)
}

// renderBody draws the table, the preview, or both depending on the layout.
func (m *Model) renderBody() string {
	renderTable := func() string {
		width, height := m.tableBox.contentSize()
		return m.tableBox.render(m.renderTable(width, height), m.focus == focusList)
	}
	renderPreview := func() string {
		return m.previewBox.render(m.renderPreview(m.previewWidth), m.focus == focusDetail)
	}
	switch {
	case m.split:
		gap := fitBlock("", paneGap, m.bodyH)
		return lipgloss.JoinHorizontal(lipgloss.Top, renderTable(), gap, renderPreview())
	case m.stacked:
		gap := fitBlock("", m.width, paneGap)
		return lipgloss.JoinVertical(lipgloss.Left, renderTable(), gap, renderPreview())
	case m.focus == focusDetail:
		return renderPreview()
	default:
		return renderTable()
	}
}

// renderPreview draws the inner title bar and scrolling detail. The pane
// frame supplies the padding for both, so this content has no inner frame.
func (m *Model) renderPreview(width int) string {
	body := fitBlock(m.detail.View(), width, m.detail.Height)
	if !m.previewHeader {
		return body
	}
	parts := []string{m.previewBar(width)}
	if run, ok := m.selectedRun(); ok && m.pins > 0 {
		title := oneLine(run.Title)
		if title == "" {
			title = "(untitled)"
		}
		parts = append(parts, valueStyle.Bold(true).Render(ansi.Truncate(title, width, "…")))
		if m.pins > 1 {
			parts = append(parts, dimStyle.Render(ansi.Truncate(runMeta(run), width, "…")))
		}
	} else {
		for range m.pins {
			parts = append(parts, "")
		}
	}
	return lipgloss.JoinVertical(lipgloss.Left, append(parts, body)...)
}

// runMeta is the one-line attempt/turn/workflow summary under the preview title.
func runMeta(run daemon.LiveRun) string {
	meta := fmt.Sprintf("attempt %d · turn %d", run.Attempt, run.Turn)
	for _, extra := range []string{run.Workflow, run.Thread} {
		if extra != "" {
			meta += " · " + oneLine(extra)
		}
	}
	return meta
}

func (m *Model) previewBar(width int) string {
	style := lipgloss.NewStyle().Foreground(colFaint).Background(colBarBg).Bold(true)
	if m.focus == focusDetail || m.stacked {
		style = valueStyle.Background(colBarBg).Bold(true)
	}
	label := "Preview"
	if run, ok := m.selectedRun(); ok {
		now := m.clock()
		stalled := stalledFor(run, m.alive, now)
		icon, phaseStyle, word := presentPhase(run.Phase, m.alive, stalled > 0)
		bg := lipgloss.NewStyle().Background(colBarBg)
		label = style.Render(oneLine(run.IssueID)) + bg.Render("  ") +
			phaseStyle.Background(colBarBg).Render(icon+" "+word)
		timing := ""
		switch {
		case !run.WakeAt.IsZero():
			timing = "retry " + countdownText(run.WakeAt.Sub(now))
		case stalled > 0:
			timing = "silent " + shortAge(stalled)
		case m.alive && !run.LastOutputAt.IsZero() && run.Phase == "running":
			timing = "output " + ageText(now.Sub(run.LastOutputAt)) + " ago"
		}
		if timing != "" && lipgloss.Width(label)+lipgloss.Width(timing)+4 <= width {
			label += bg.Render("  ") + lipgloss.NewStyle().Foreground(colFaint).Background(colBarBg).Render(timing)
		}
	}
	return lipgloss.NewStyle().Background(colBarBg).Width(width).MaxWidth(width).
		Render(ansi.Truncate(label, width, "…"))
}

// paneAt maps a screen cell to the pane drawn there.
func (m *Model) paneAt(x, y int) (pane focusArea, ok bool) {
	if (m.split || m.stacked || m.focus == focusDetail) && m.previewBox.contains(x, y) {
		return focusDetail, true
	}
	if (m.split || m.stacked || m.focus == focusList) && m.tableBox.contains(x, y) {
		return focusList, true
	}
	return focusList, false
}

func (m *Model) scrollMouse(msg tea.MouseMsg) {
	pane, ok := m.paneAt(msg.X, msg.Y)
	if !ok {
		return
	}
	if pane == focusDetail {
		m.detail, _ = m.detail.Update(msg)
		return
	}
	if msg.Button == tea.MouseButtonWheelUp {
		m.list.CursorUp()
	} else {
		m.list.CursorDown()
	}
	m.syncSelection()
}

// position reports "3/7" for the selected row of the current view.
func (m *Model) position() string {
	n := len(m.list.VisibleItems())
	if n == 0 {
		return "0/0"
	}
	return fmt.Sprintf("%d/%d", m.list.Index()+1, n)
}
