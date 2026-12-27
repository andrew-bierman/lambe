package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"
)

type paletteCommand struct {
	label string
	desc  string // searched along with the label and shown for the selected row
	hint  string // the key that does the same thing, shown at the right edge
	run   func() tea.Cmd
}

// QueueWorkflow describes an explicitly selectable workflow in the queue palette.
type QueueWorkflow struct {
	Name    string
	Preview string
	Queue   func(string) (string, error)
}

type commandPalette struct {
	input         textinput.Model
	commands      []paletteCommand
	selected      int
	queueForm     bool
	workflow      QueueWorkflow
	renameID      string
	confirmID     string
	confirmLabel  string
	confirmRemove func(string) error
}

type commandResult struct {
	err    error
	status string
	queued bool
}

func (p *commandPalette) matches() []paletteCommand {
	query := strings.TrimSpace(p.input.Value())
	if query == "" {
		return p.commands
	}
	labels := make([]string, len(p.commands))
	for i, c := range p.commands {
		labels[i] = c.label
	}
	var matches []paletteCommand
	seen := make(map[int]bool)
	for _, r := range fuzzy.Find(query, labels) { // best label match first
		matches = append(matches, p.commands[r.Index])
		seen[r.Index] = true
	}
	for i, c := range p.commands { // then commands whose description mentions the query
		if !seen[i] && strings.Contains(strings.ToLower(c.desc), strings.ToLower(query)) {
			matches = append(matches, c)
		}
	}
	return matches
}

func (m *Model) openPalette() tea.Cmd {
	p := &commandPalette{input: textinput.New()}
	p.input.Prompt = "› "
	p.input.Placeholder = "Search commands"
	p.commands = m.paletteCommands(p)
	m.palette = p
	return p.input.Focus()
}

// paletteCommands builds the command table for the current selection. The key
// hints are checked against the keyMap by a test.
func (m *Model) paletteCommands(p *commandPalette) []paletteCommand {
	cmds := []paletteCommand{
		{"Show run queue", "all runs in flight", "1", func() tea.Cmd { m.setHistory(false); m.setFocus(focusList); return nil }},
		{"Show runs needing attention", "retries, deferred, interrupted, failed gates", "2", func() tea.Cmd { m.setQueueView(false, true); m.setFocus(focusList); return nil }},
		{"Show attempt history", "finished attempts", "3", func() tea.Cmd { m.setHistory(true); m.setFocus(focusList); return nil }},
		{"Show activity chart", "breakdown of runs and outcomes", "", func() tea.Cmd { m.showActivity = true; return nil }},
		{"Show key help", "every key for this view", "?", func() tea.Cmd { m.openHelp(); return nil }},
	}
	if run, ok := m.selectedRun(); ok {
		editable := !m.snapshotOnly && !m.showHistory && !m.unsafeTaskIDs[run.IssueID] &&
			(run.Phase == "ready" || run.Phase == "queued")
		if editable {
			cmds = append(cmds, m.taskMutationCommands(run.IssueID)...)
		}
		if editable && m.renameTask != nil {
			cmds = append(cmds, paletteCommand{"Rename selected task", "update its title before an agent claims it", "", func() tea.Cmd {
				p.renameID = run.IssueID
				p.input.SetValue(run.Title)
				p.input.Placeholder = "Task title"
				p.input.CharLimit = 160
				m.palette = p
				return p.input.Focus()
			}})
		}
		cmds = append(cmds,
			paletteCommand{"Inspect selected run", "focus the detail pane", "enter", func() tea.Cmd { m.setFocus(focusDetail); return nil }},
			paletteCommand{"Jump to latest output", "scroll details to the bottom", "G", func() tea.Cmd {
				m.setFocus(focusDetail)
				m.detail.GotoBottom()
				return nil
			}},
		)
		if !m.snapshotOnly {
			cmds = append(cmds,
				paletteCommand{"Copy issue ID", "to the clipboard (OSC 52)", "yy", m.copyID},
				paletteCommand{"Copy last output", "the selected run's output tail", "yo", m.copyOutput},
			)
		}
		if run.Workspace != "" {
			cmds = append(cmds,
				paletteCommand{"Copy workspace path", "to the clipboard (OSC 52)", "yw", m.copyWorkspace},
				paletteCommand{"Open workspace in file manager", "Finder or xdg-open", "o", func() tea.Cmd { return m.openWorkspace(false) }},
				paletteCommand{"Open workspace in $EDITOR", "suspends the dashboard while the editor runs", "O", func() tea.Cmd { return m.openWorkspace(true) }},
			)
		}
		if m.sessionContext != nil && run.Thread != "" {
			cmds = append(cmds, paletteCommand{"Show agent session details", "provider and workspace of the agent session", "", func() tea.Cmd {
				return readAgentSession(m.sessionContext, run.Thread)
			}})
		}
		if m.path != "" && run.Workspace != "" {
			cmds = append(cmds, paletteCommand{"Open run workspace shell", "a shell in the run workspace", "", func() tea.Cmd {
				return openDirectoryShell(run.Workspace)
			}})
		}
	}
	if m.trackerPath != "" {
		cmds = append(cmds, paletteCommand{"Open task-store shell", "a shell in the task-store directory", "", func() tea.Cmd {
			return openDirectoryShell(m.trackerPath)
		}})
	}
	return append(cmds, m.queueCommands(p)...)
}

func (m *Model) taskMutationCommands(id string) []paletteCommand {
	var cmds []paletteCommand
	if move := m.taskActions.Move; move != nil && len(m.queueWorkflows) > 1 {
		cmds = append(cmds, paletteCommand{"Move selected task", "change its workflow before dispatch", "", func() tea.Cmd {
			p := &commandPalette{input: textinput.New()}
			p.input.Prompt = "› "
			p.input.Placeholder = "Destination workflow"
			for _, workflow := range m.queueWorkflows {
				p.commands = append(p.commands, paletteCommand{
					"Move to " + workflow.Name, workflow.Preview, "", func() tea.Cmd {
						return func() tea.Msg {
							return commandResult{status: "Moved " + id + " to " + workflow.Name, err: move(id, workflow.Name)}
						}
					},
				})
			}
			m.palette = p
			return p.input.Focus()
		}})
	}
	if remove := m.taskActions.Remove; remove != nil {
		label := m.taskActions.RemoveLabel
		cmds = append(cmds, paletteCommand{label + " selected task", "requires exact task ID confirmation", "", func() tea.Cmd {
			p := &commandPalette{
				input: textinput.New(), confirmID: id, confirmLabel: label, confirmRemove: remove,
			}
			p.input.Prompt = "› "
			p.input.Placeholder = "Task ID"
			m.palette = p
			return p.input.Focus()
		}})
	}
	return cmds
}

func (m *Model) canQueueTask() bool {
	return !m.snapshotOnly && !m.queuePending &&
		(len(m.queueWorkflows) > 0 || m.queueTask != nil || m.path == "")
}

func (m *Model) queueCommands(p *commandPalette) []paletteCommand {
	if !m.canQueueTask() {
		return nil
	}
	choices := m.queueWorkflows
	if len(choices) == 0 {
		choices = []QueueWorkflow{{Queue: m.queueTask}}
	}
	cmds := make([]paletteCommand, 0, len(choices))
	for _, choice := range choices {
		label := "Queue an agent task"
		if choice.Name != "" {
			label = "Queue task · " + choice.Name
		}
		cmds = append(cmds, paletteCommand{label, "add a task for the daemon to run", "", func() tea.Cmd {
			p.queueForm = true
			p.workflow = choice
			p.input.SetValue("")
			p.input.Placeholder = "Task title"
			p.input.CharLimit = 160
			m.palette = p
			return p.input.Focus()
		}})
	}
	return cmds
}

func (m *Model) openNewTask() tea.Cmd {
	p := &commandPalette{input: textinput.New()}
	p.input.Prompt = "› "
	p.input.Placeholder = "Choose a workflow"
	p.commands = m.queueCommands(p)
	switch len(p.commands) {
	case 0:
		return m.showToast("Task creation is unavailable in this view", true, false)
	case 1:
		return p.commands[0].run()
	default:
		m.palette = p
		return p.input.Focus()
	}
}

func (m *Model) updatePalette(msg tea.KeyMsg) tea.Cmd {
	p := m.palette
	if p.confirmID != "" && msg.Type == tea.KeyEnter {
		if p.input.Value() != p.confirmID {
			return nil
		}
		m.palette = nil
		return func() tea.Msg {
			return commandResult{status: p.confirmLabel + " request applied to " + p.confirmID, err: p.confirmRemove(p.confirmID)}
		}
	}
	if p.renameID != "" && msg.Type == tea.KeyEnter {
		title := strings.TrimSpace(p.input.Value())
		if title == "" {
			return nil
		}
		m.palette = nil
		rename := m.renameTask
		return func() tea.Msg {
			return renameTaskMsg{id: p.renameID, title: title, err: rename(p.renameID, title)}
		}
	}
	if p.queueForm && msg.Type == tea.KeyEnter {
		title := strings.TrimSpace(p.input.Value())
		if title == "" {
			return nil
		}
		m.palette = nil
		return m.submitTask(title, p.workflow.Queue)
	}
	switch msg.Type {
	case tea.KeyCtrlC:
		return tea.Quit
	case tea.KeyEsc:
		m.palette = nil
	case tea.KeyEnter:
		matches := p.matches()
		if len(matches) > 0 {
			m.palette = nil
			return matches[min(len(matches)-1, max(0, p.selected))].run()
		}
	case tea.KeyUp:
		if p.renameID != "" || p.confirmID != "" {
			return nil
		}
		p.selected = max(0, p.selected-1)
	case tea.KeyDown:
		if p.renameID != "" || p.confirmID != "" {
			return nil
		}
		p.selected = min(p.selected+1, max(0, len(p.matches())-1))
	default:
		before := p.input.Value()
		var cmd tea.Cmd
		p.input, cmd = p.input.Update(msg)
		if before != p.input.Value() {
			p.selected = 0
		}
		return cmd
	}
	return nil
}

func (m *Model) renderPalette() string {
	p := m.palette
	width := max(1, min(56, m.width-4))
	frame := m.width >= 12 && m.height >= 6
	p.input.Width = max(1, width-3)
	heading := headerStyle.Width(width).MaxWidth(width)
	if p.confirmID != "" {
		return m.centerPanel([]string{
			heading.Render(p.confirmLabel + " task"), valueStyle.Render("Type " + p.confirmID + " to confirm"),
			p.input.View(), dimStyle.Render("Esc cancel  ↵ confirm"),
		}, width, frame)
	}
	if p.renameID != "" {
		return m.centerPanel([]string{
			heading.Render("Rename task"), p.input.View(), dimStyle.Render("Esc cancel  ↵ save"),
		}, width, frame)
	}
	if p.queueForm {
		title := "Queue an agent task"
		if p.workflow.Name != "" {
			title = "Queue task · " + p.workflow.Name
		}
		lines := []string{heading.Render(title), p.input.View()}
		if p.workflow.Preview != "" && m.height >= 8 {
			lines = append(lines, dimStyle.Render(p.workflow.Preview))
		}
		return m.centerPanel(append(lines, dimStyle.Render("Esc cancel  ↵ queue")), width, frame)
	}

	lines := []string{heading.Render("Commands"), p.input.View()}
	matches := p.matches()
	if len(matches) == 0 {
		lines = append(lines, dimStyle.Render("No matching commands"))
	}
	showDesc := p.selected < len(matches) && matches[p.selected].desc != "" && m.height >= 10
	reserved := 3 // heading, input, and key hints
	if frame {
		reserved += 2
	}
	if showDesc {
		reserved++
	}
	rows := max(1, m.height-reserved)
	start := min(len(matches), max(0, p.selected-rows+1))
	for i, command := range matches[start:min(len(matches), start+rows)] {
		label := command.label
		if command.hint != "" {
			pad := max(1, width-4-lipgloss.Width(label)-lipgloss.Width(command.hint))
			label += strings.Repeat(" ", pad) + command.hint
		}
		if start+i == p.selected {
			lines = append(lines, heading.Render("› "+label))
		} else {
			lines = append(lines, "  "+label)
		}
	}
	if showDesc {
		lines = append(lines, dimStyle.Render(matches[p.selected].desc))
	}
	lines = append(lines, dimStyle.Render("↑↓ select   Enter run   Esc close"))
	return m.centerPanel(lines, width, frame)
}

func (m *Model) centerPanel(lines []string, width int, frame bool) string {
	parts := strings.Split(strings.Join(lines, "\n"), "\n") // lines may hold embedded newlines
	for i, line := range parts {
		parts[i] = ansi.Truncate(line, width, "…")
	}
	content := strings.Join(parts, "\n")
	if frame {
		content = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Width(width + 2).Render(content)
	}
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center,
		lipgloss.NewStyle().MaxHeight(m.height).Render(content))
}

func (m *Model) submitTask(title string, queue func(string) (string, error)) tea.Cmd {
	if m.path == "" {
		id := m.nextDemoID()
		m.snapshot.Runs = append(m.snapshot.Runs, daemon.LiveRun{
			Progress:  symphony.Progress{IssueID: id, Title: title, Phase: "queued"},
			UpdatedAt: m.clock(),
		})
		m.setHistory(false)
		m.setRuns(m.snapshot.Runs)
		return m.showToast("Queued "+id, false, false)
	}
	m.queuePending = true
	m.showToast("Queuing…", false, true)
	return func() tea.Msg {
		id, err := queue(title)
		if err != nil {
			return commandResult{err: err, queued: true}
		}
		return commandResult{status: "Queued " + id, queued: true}
	}
}

func openDirectoryShell(path string) tea.Cmd {
	if !filepath.IsAbs(path) {
		return func() tea.Msg { return commandResult{err: fmt.Errorf("shell requires an absolute path: %s", path)} }
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		if runtime.GOOS == "windows" {
			shell = cmp.Or(os.Getenv("COMSPEC"), "cmd.exe")
		} else {
			shell = "/bin/sh"
		}
	}
	cmd := exec.Command(shell) // #nosec G204 G702 -- launch the user's configured shell without interpolating arguments.
	cmd.Dir = path
	return runForeground(cmd)
}

type agentSessionMsg struct {
	thread  string
	details string
	err     error
}

func readAgentSession(ctx context.Context, thread string) tea.Cmd {
	return func() tea.Msg {
		result := agentSessionMsg{thread: thread}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "showagent", "list", "--json")
		cmd.WaitDelay = time.Second
		output, err := cmd.Output()
		if err != nil {
			result.err = fmt.Errorf("could not list Show Agent sessions: %w", err)
			return result
		}
		var sessions []struct{ ID, Provider, Workspace, Updated string }
		if err := json.Unmarshal(output, &sessions); err != nil {
			result.err = fmt.Errorf("decode Show Agent session list: %w", err)
			return result
		}
		for _, session := range sessions {
			if session.ID != thread {
				continue
			}
			if result.details != "" {
				result.err = errors.New("multiple Show Agent sessions match this run")
				return result
			}
			result.details = cleanTaskText(fmt.Sprintf("Agent session\nProvider: %s\nUpdated: %s\nWorkspace: %s", session.Provider, session.Updated, session.Workspace))
		}
		if result.details == "" {
			result.err = errors.New("no local Show Agent session matches this run")
		}
		return result
	}
}
