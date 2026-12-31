// Package tui implements the lambe dashboard on top of Bubbles components.
//
// The dashboard is a pure viewer over the same live.json snapshot that
// `lambe logs` reads. It composes established Bubbles widgets rather than
// hand-rolling terminal layout:
//
//   - bubbles/list      run list with navigation, paging, and filtering
//   - bubbles/viewport  scrollable run detail and agent output
//   - bubbles/help      keybinding footer
//   - bubbles/spinner   refresh indicator
//
// Wide terminals show the list and detail side by side. Narrow terminals
// show the focused pane, with Enter opening details and Esc returning to runs.
// Tab switches panes and "/" filters the list.
package tui

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// runItem adapts a live run to the bubbles/list Item interface.
type runItem struct {
	run  daemon.LiveRun
	live bool // the daemon is alive, so silence means a stall rather than history
	// attempts is how many attempts of the issue the history row stands for;
	// zero outside the history view.
	attempts int
	now      func() time.Time // time source for FilterValue; nil means time.Now
}

// stallAfter is the stall threshold (supervisor.stall_after). Run sets it once
// before the program starts; the default matches the daemon and state API.
var stallAfter = config.DefaultStallAfter

// shortAge renders a whole-minute duration as "4m" or "1h5m".
func shortAge(d time.Duration) string {
	return strings.TrimSuffix(strings.Replace(d.String(), "m0s", "m", 1), "0s")
}

// stalledFor reports how long an active run has been silent past the stall
// threshold, rounded to a minute. A stopped daemon's rows are never stalled.
func stalledFor(run daemon.LiveRun, live bool, now time.Time) time.Duration {
	if !live {
		return 0
	}
	if silent := daemon.StalledFor(run, now, stallAfter); silent > 0 {
		return max(silent.Round(time.Minute), time.Minute)
	}
	return 0
}

// Model is the Bubble Tea dashboard model.
type Model struct {
	path           string
	keys           keyMap
	trackerPath    string
	palette        *commandPalette
	toast          toast
	toastSeq       int
	now            func() time.Time // time source; nil means time.Now
	demoAt         time.Time
	demo           bool // RunDemo: keep the sample runs from aging into stalls
	snapshotOnly   bool // saved data has no live connection or commands
	queueTask      func(string) (string, error)
	renameTask     func(id, title string) error
	taskActions    TaskActions
	unsafeTaskIDs  map[string]bool
	queueWorkflows []QueueWorkflow
	queuePending   bool
	showActivity   bool
	showHelp       bool
	yank           bool // y was pressed; the next key picks what to copy
	yankSeq        int  // identifies the y press a pending timeout belongs to
	acts           actions
	helpVP         viewport.Model
	readiness      func() ([]tracker.ReadinessRow, error)
	upcoming       []daemon.LiveRun
	readinessErr   error

	sessionContext context.Context
	agentSession   agentSessionMsg

	list        list.Model
	filterTerms []filterTerm // parsed active filter, for match highlighting
	detail      viewport.Model
	detailKey   detailCacheKey
	help        help.Model
	spinner     spinner.Model

	snapshot        daemon.LiveSnapshot
	alive           bool
	historyRev      uint64
	historyKey      historyCacheKey
	historyCached   [][]daemon.LiveRun
	historyHeads    []daemon.LiveRun
	historyCounts   map[string]int
	historyByIssue  map[string][]daemon.LiveRun
	idWidthValid    bool
	idWidthLen      int
	idWidthHead     *list.Item
	idWidthCached   int
	wfLabelKey      workflowCacheKey
	wfLabelCached   string
	err             error
	missing         bool // the snapshot file does not exist
	reader          *snapshotReader
	reading         bool // a snapshot read is in flight
	forceNext       bool // run a forced read when the in-flight one lands
	bannerH         int
	width           int
	height          int
	focus           focusArea
	selectedID      string
	selectedAt      time.Time
	selectedAttempt int
	showHistory     bool
	showAttention   bool
	loading         bool
	stacked         bool
	split           bool
	colHeader       bool
	previewHeader   bool
	tabsH           int
	bodyH           int
	pins            int
	tableWidth      int
	previewWidth    int
	tableBox        paneBox
	previewBox      paneBox
}

type readinessMsg struct {
	rows []tracker.ReadinessRow
	err  error
}

type renameTaskMsg struct {
	id    string
	title string
	err   error
}

func (m *Model) readReadiness(after time.Duration) tea.Cmd {
	read := m.readiness
	if read == nil {
		return nil
	}
	return tea.Tick(after, func(time.Time) tea.Msg {
		rows, err := read()
		return readinessMsg{rows, err}
	})
}

// clock is the model's time source, so tests can pin or advance it per model.
func (m *Model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// New creates a dashboard that reads the live snapshot at path.
func New(path string) *Model {
	m := &Model{
		path:    path,
		loading: true,
	}
	if path != "" {
		m.reader = &snapshotReader{path: path}
	}
	m.keys = defaultKeyMap(&m.focus)
	m.acts = systemActions{out: os.Stdout}
	m.list = list.New(nil, rowDelegate{}, 0, 0)
	m.list.SetShowHelp(false)
	m.list.SetShowTitle(false)
	m.list.SetShowStatusBar(false)
	m.list.SetShowPagination(false)
	m.list.SetShowFilter(false) // the table draws its own filter prompt
	m.list.FilterInput.Prompt = "/ "
	m.list.Filter = filterRuns
	m.list.DisableQuitKeybindings()

	m.detail = viewport.New(0, 0)

	m.help = help.New()
	m.help.ShowAll = false
	shortcut := valueStyle.Bold(true)
	helpText := dimStyle
	m.help.Styles.ShortKey, m.help.Styles.FullKey = shortcut, shortcut
	m.help.Styles.ShortDesc, m.help.Styles.FullDesc = helpText, helpText
	m.help.Styles.ShortSeparator, m.help.Styles.FullSeparator = helpText, helpText

	m.spinner = spinner.New()
	m.spinner.Spinner = spinner.Dot
	return m
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	if m.path == "" {
		if m.demo {
			m.demoAt = m.clock()
			return demoTick()
		}
		return nil
	}
	return tea.Batch(m.readNow(false), tick(), m.spinner.Tick, m.readReadiness(0))
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		follow := !m.showHistory && !m.showAttention && m.detail.AtBottom()
		m.width = msg.Width
		m.height = msg.Height
		if m.width < splitWidth && m.list.FilterState() == list.Filtering {
			m.setFocus(focusList)
		}
		m.layout()
		m.refreshDetail(follow)
		if m.showHelp {
			m.layoutHelp()
		}
		return m, nil

	case snapshotMsg:
		m.loading = false
		m.reading = false
		var next tea.Cmd
		if m.forceNext {
			m.forceNext = false
			next = m.readNow(true)
		}
		if msg.unchanged && msg.err == nil {
			// Same file as the last poll: only the daemon's liveness can differ.
			if m.alive != msg.alive {
				m.alive = msg.alive
				m.historyRev++
				m.setRuns(m.visibleRuns())
				m.refreshDetail(!m.showHistory && !m.showAttention && m.detail.AtBottom())
			}
			m.syncHealth()
			return m, next
		}
		if msg.err != nil {
			// Keep the last good snapshot on errors (for example a daemon
			// restart rewriting the file) instead of flashing empty; the
			// health banner says the data is not current.
			m.missing = errors.Is(msg.err, os.ErrNotExist)
			m.err = nil
			if !m.missing {
				m.err = msg.err
			}
			m.syncHealth()
			return m, next
		}
		m.err, m.missing = nil, false
		runs, history := m.snapshot.Runs, m.snapshot.History
		runsChanged := !slices.Equal(runs, msg.snapshot.Runs)
		historyChanged := !slices.Equal(history, msg.snapshot.History)
		if runsChanged {
			runs = slices.Clone(msg.snapshot.Runs)
		}
		if historyChanged {
			history = slices.Clone(msg.snapshot.History)
		}
		m.snapshot = msg.snapshot
		m.snapshot.Runs, m.snapshot.History = runs, history
		aliveChanged := m.alive != msg.alive
		m.alive = msg.alive
		if runsChanged || aliveChanged || historyChanged {
			m.historyRev++
		}
		if runsChanged || aliveChanged || (m.showHistory && historyChanged) {
			m.setRuns(m.visibleRuns())
			m.refreshDetail(!m.showHistory && !m.showAttention && m.detail.AtBottom())
		}
		m.syncHealth()
		return m, next

	case agentSessionMsg:
		if selected, ok := m.selectedRun(); ok && selected.Thread == msg.thread {
			m.agentSession = msg
			m.setFocus(focusDetail)
			m.refreshDetail(false)
			m.detail.GotoTop()
		}
		return m, nil

	case readinessMsg:
		m.readinessErr = msg.err
		if msg.err == nil {
			upcoming := make([]daemon.LiveRun, 0, len(msg.rows))
			m.unsafeTaskIDs = make(map[string]bool)
			stripJoiners := strings.NewReplacer("\u200c", "", "\u200d", "")
			for _, row := range msg.rows {
				id := stripJoiners.Replace(cleanTaskText(row.ID))
				if id != row.ID {
					m.unsafeTaskIDs[id] = true
				}
				phase := "ready"
				reason := row.Reason
				if row.Blocked {
					phase = "blocked"
					var blockers []string
					for _, blocker := range row.Blockers {
						blockers = append(blockers, blocker.ID+" · "+blocker.Title)
					}
					if len(blockers) > 0 {
						reason += "\n\nBlocked by\n" + strings.Join(blockers, "\n")
					}
				}
				upcoming = append(upcoming, daemon.LiveRun{
					Progress: symphony.Progress{IssueID: id, Title: strings.Join(strings.Fields(cleanTaskText(row.Title)), " "), Phase: phase},
					Tail:     reason,
				})
			}
			if !slices.Equal(m.upcoming, upcoming) {
				m.upcoming = upcoming
				if !m.showHistory {
					m.setRuns(m.visibleRuns())
					m.refreshDetail(false)
				}
			}
		}
		return m, m.readReadiness(15 * time.Second)

	case list.FilterMatchesMsg:
		// The current results were applied synchronously; this message may be stale.
		return m, nil

	case tickMsg:
		m.syncHealth()
		return m, tea.Batch(m.readNow(false), tick())

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case tea.KeyMsg:
		if m.showHelp {
			return m, m.updateHelp(msg)
		}
		if m.showActivity {
			switch msg.Type {
			case tea.KeyCtrlC:
				return m, tea.Quit
			case tea.KeyEsc, tea.KeyEnter:
				m.showActivity = false
			}
			if key.Matches(msg, m.keys.Close) {
				m.showActivity = false
			}
			if key.Matches(msg, m.keys.Commands) {
				m.showActivity = false
				return m, m.openPalette()
			}
			return m, nil
		}
		if m.palette != nil {
			return m, m.updatePalette(msg)
		}
		return m.handleKey(msg)
	case renameTaskMsg:
		if msg.err != nil {
			return m, m.showToast(msg.err.Error(), true, false)
		}
		for i := range m.upcoming {
			if m.upcoming[i].IssueID == msg.id {
				m.upcoming[i].Title = cleanTaskText(msg.title)
				break
			}
		}
		m.setRuns(m.visibleRuns())
		m.refreshDetail(false)
		return m, m.showToast("Renamed "+msg.id, false, false)
	case commandResult:
		if msg.queued {
			m.queuePending = false
		}
		switch {
		case msg.err != nil:
			return m, m.showToast(msg.err.Error(), true, false)
		case msg.status != "":
			return m, m.showToast(msg.status, false, false)
		}
		return m, nil
	case yankExpiredMsg:
		if m.yank && msg.seq == m.yankSeq {
			m.yank = false
			return m, m.showToast("Copy cancelled: no key within 3 s", false, false)
		}
		return m, nil
	case toastExpiredMsg:
		if msg.seq == m.toast.seq {
			m.toast = toast{}
		}
		return m, nil
	case demoTickMsg:
		m.advanceDemo(time.Time(msg))
		return m, demoTick()
	case tea.MouseMsg:
		if m.palette != nil || m.showActivity || m.showHelp {
			return m, nil
		}
		if m.list.FilterState() != list.Filtering && (msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown) {
			m.scrollMouse(msg)
			return m, nil
		}
	}

	if m.palette != nil {
		var cmd tea.Cmd
		m.palette.input, cmd = m.palette.input.Update(msg)
		return m, cmd
	}
	if m.list.FilterState() == list.Filtering {
		return m, m.updateFilter(msg)
	}
	// Non-key messages (mouse, etc.) go to the focused component.
	cmds = append(cmds, m.updateFocused(msg))
	return m, tea.Batch(cmds...)
}

func (m *Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Filtering captures all keys except ctrl+c.
	if m.list.FilterState() == list.Filtering {
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
		return m, m.updateFilter(msg)
	}

	if m.yank {
		return m, m.handleYank(msg)
	}
	switch {
	case key.Matches(msg, m.keys.Copy):
		m.yank = true
		m.yankSeq++
		seq := m.yankSeq
		m.showToast("copy: y id · w workspace · o output · esc cancel", false, true)
		return m, tea.Tick(yankTimeout, func(time.Time) tea.Msg { return yankExpiredMsg{seq} })
	case key.Matches(msg, m.keys.Open):
		return m, m.openWorkspace(false)
	case key.Matches(msg, m.keys.OpenEditor):
		return m, m.openWorkspace(true)
	case m.focus == focusDetail && msg.String() == "q":
		m.setFocus(focusList) // back out before quitting
		return m, nil
	case key.Matches(msg, m.keys.Quit):
		return m, tea.Quit
	case key.Matches(msg, m.keys.Focus):
		if m.focus == focusList {
			m.setFocus(focusDetail)
		} else {
			m.setFocus(focusList)
		}
		return m, nil
	case m.focus == focusList && m.selectedID != "" && key.Matches(msg, m.keys.OpenRun):
		m.setFocus(focusDetail)
		return m, nil
	case m.focus == focusDetail && key.Matches(msg, m.keys.Back):
		m.setFocus(focusList)
		return m, nil
	case key.Matches(msg, m.keys.Commands):
		return m, m.openPalette()
	case m.canQueueTask() && key.Matches(msg, m.keys.NewTask):
		return m, m.openNewTask()
	case m.combined() && !m.snapshotOnly && key.Matches(msg, m.keys.NewTask):
		return m, m.showToast("Several stores: run lambe tui --store NAME to add tasks", true, false)
	case key.Matches(msg, m.keys.Refresh):
		return m, m.readNow(true)
	case msg.String() == "1":
		m.setQueueView(false, false)
		return m, nil
	case msg.String() == "2":
		m.setQueueView(false, true)
		return m, nil
	case msg.String() == "3":
		m.setHistory(true)
		return m, nil
	case key.Matches(msg, m.keys.Attention):
		m.setQueueView(false, !m.showAttention)
		return m, nil
	case key.Matches(msg, m.keys.History):
		m.setHistory(!m.showHistory)
		return m, nil
	case key.Matches(msg, m.keys.Help):
		m.openHelp()
		return m, nil
	case key.Matches(msg, m.keys.Filter):
		if m.width < splitWidth {
			m.setFocus(focusList)
		}
		var cmd tea.Cmd
		m.list, cmd = m.list.Update(msg)
		m.syncSelection()
		return m, cmd
	}

	if m.focus == focusDetail {
		if m.scrollDetail(msg) {
			return m, nil
		}
		return m, m.updateFocused(msg)
	}

	var cmd tea.Cmd
	m.list, cmd = m.list.Update(msg)
	m.syncSelection()
	return m, cmd
}

func (m *Model) updateFilter(msg tea.Msg) tea.Cmd {
	query := m.list.FilterInput.Value()
	var cmd tea.Cmd
	m.list, cmd = m.list.Update(msg)
	if current := m.list.FilterInput.Value(); m.list.FilterState() == list.Filtering && current != query {
		// Bubbles' queued filter shares the old rune slice, which text edits can overwrite.
		m.list.FilterInput.SetValue(current)
		// Update matches before Enter can accept the query, while keeping cursor commands.
		m.replaceListItems(m.list.Items())
	}
	m.syncSelection()
	return cmd
}

func (m *Model) setFocus(focus focusArea) {
	m.focus = focus
}

// scrollDetail applies viewport scrolling keys when the detail pane has focus.
func (m *Model) scrollDetail(msg tea.KeyMsg) bool {
	switch {
	case key.Matches(msg, m.keys.ScrollUp):
		m.detail.ScrollUp(1)
		return true
	case key.Matches(msg, m.keys.ScrollDn):
		m.detail.ScrollDown(1)
		return true
	case key.Matches(msg, m.keys.PageUp):
		m.detail.HalfPageUp()
		return true
	case key.Matches(msg, m.keys.PageDown):
		m.detail.HalfPageDown()
		return true
	case key.Matches(msg, m.keys.GoTop):
		m.detail.GotoTop()
		return true
	case key.Matches(msg, m.keys.GoBottom):
		m.detail.GotoBottom()
		return true
	}
	return false
}

func (m *Model) updateFocused(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	if m.focus == focusDetail {
		m.detail, cmd = m.detail.Update(msg)
	} else {
		m.list, cmd = m.list.Update(msg)
	}
	return cmd
}

func (m *Model) setHistory(show bool) {
	m.setQueueView(show, false)
}

func (m *Model) setQueueView(history, attention bool) {
	if m.showHistory == history && m.showAttention == attention {
		return
	}
	m.showHistory, m.showAttention = history, attention
	m.setFocus(focusList)
	m.list.ResetSelected()
	m.selectedID = ""
	m.setRuns(m.visibleRuns())
	m.refreshDetail(!history && !attention)
	if history || attention {
		m.detail.GotoTop()
	}
}

// View implements tea.Model.
func (m *Model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return "Initializing..."
	}
	content := m.dashboardView()
	if width, height := lipgloss.Size(content); width == m.width && height == m.height {
		return content
	}
	return fitBlock(content, m.width, m.height)
}

func (m *Model) dashboardView() string {
	if m.showHelp {
		return m.renderHelp()
	}
	if m.showActivity {
		return m.renderActivity()
	}
	if m.palette != nil {
		return m.renderPalette()
	}

	footer := fitBlock(m.renderFooter(), m.width, 1)
	if m.height == 1 {
		return footer
	}
	parts := []string{fitBlock(m.renderHeader(), m.width, 1)}
	if m.bannerH > 0 {
		parts = append(parts, fitBlock(m.renderBanner(), m.width, m.bannerH))
	}
	if m.tabsH > 0 {
		parts = append(parts, fitBlock(m.renderTabs(), m.width, m.tabsH))
	}
	if m.bodyH > 0 {
		body := ""
		if m.loading && m.snapshot.UpdatedAt.IsZero() && len(m.upcoming) == 0 {
			waiting := ansi.Truncate(m.spinner.View()+" Waiting for lambe daemon...", m.width, "…")
			body = lipgloss.Place(m.width, m.bodyH, lipgloss.Center, lipgloss.Center, waiting)
		} else {
			body = m.renderBody()
		}
		parts = append(parts, body)
	}
	return lipgloss.JoinVertical(lipgloss.Left, append(parts, footer)...)
}

// detailContent formats one run for the detail viewport.
// oneLine collapses s to a single line without control bytes, for ids and
// names that reach the screen unfiltered.
func oneLine(s string) string {
	if isCleanOneLine(s) {
		return s
	}
	return strings.Join(strings.Fields(cleanTaskText(s)), " ")
}

// isCleanOneLine reports whether s is already clean printable ASCII with no
// leading, trailing, or repeated spaces, avoiding allocations on the hot
// render path.
func isCleanOneLine(s string) bool {
	if len(s) == 0 {
		return true
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	prevSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f {
			return false
		}
		if c == ' ' {
			if prevSpace {
				return false
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
	}
	return true
}

func cleanTaskText(s string) string {
	if isCleanTaskASCII(s) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\u200c' && r != '\u200d' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf)) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}

func isCleanTaskASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && c != '\n') || c >= 0x7f {
			return false
		}
	}
	return true
}

func truncate(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	return ansi.Truncate(s, limit, "…")
}
