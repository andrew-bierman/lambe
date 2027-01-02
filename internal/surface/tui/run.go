package tui

import (
	"context"
	"errors"
	"os"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/term"

	"github.com/andrew-bierman/lambe/internal/daemon"
	_ "github.com/andrew-bierman/lambe/internal/surface/termquery" // must run before Bubble Tea's init
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TaskActions holds optional guarded task operations for the selected store.
type TaskActions struct {
	Move        func(id, workflow string) error
	Remove      func(id string) error
	RemoveLabel string
}

// Run starts the dashboard and blocks until the user quits. loop judges the
// heartbeat of a daemon that does not publish its own limits.
func Run(ctx context.Context, path string, stall time.Duration, loop daemon.LoopLimits, trackerPath string, queue func(string) (string, error), readiness func() ([]tracker.ReadinessRow, error), rename func(id, title string) error, taskActions TaskActions, workflows ...QueueWorkflow) error {
	if stall > 0 {
		stallAfter = stall
	}
	loopLimits = loop
	model := New(path)
	model.trackerPath = trackerPath
	model.queueTask = queue
	model.renameTask = rename
	model.taskActions = taskActions
	model.readiness = readiness
	model.sessionContext = ctx
	model.queueWorkflows = workflows
	return run(ctx, model)
}

// RunSnapshot opens a saved snapshot without connecting to a daemon or task
// store. Keyboard input comes from the terminal, including when stdin is a pipe.
func RunSnapshot(ctx context.Context, snapshot daemon.LiveSnapshot, alive bool) error {
	return run(ctx, newSnapshotModel(snapshot, alive))
}

func run(ctx context.Context, model *Model) error {
	if !term.IsTerminal(os.Stdout.Fd()) {
		if model.snapshotOnly {
			return errors.New("lambe tui --snapshot needs an interactive terminal on stdout")
		}
		return errors.New("lambe tui needs an interactive terminal; use `lambe logs -follow` for pipes")
	}
	// Resolve the background before bubbletea owns stdin; the query is bounded.
	if !applyTheme(os.Getenv, lipgloss.SetHasDarkBackground) {
		dark, ok := detectBackground(os.Stdin, os.Stdout, os.Getenv("TERM"), oscBudget)
		lipgloss.SetHasDarkBackground(dark || !ok) // silent terminal: dark default
	}
	opts := programOptions(ctx)
	if model.snapshotOnly {
		opts = append(opts, tea.WithInputTTY())
	}
	p := tea.NewProgram(model, opts...)
	if _, err := p.Run(); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return nil
}

// programOptions are the options the dashboard's program always runs with;
// tests append their own input and output. ctx is the only thing that reports
// signals: with Bubble Tea's own handler as well, a signal that ended the loop
// through ctx first left that handler, and then the process, waiting forever.
func programOptions(ctx context.Context) []tea.ProgramOption {
	return []tea.ProgramOption{tea.WithContext(ctx), tea.WithoutSignalHandler(), tea.WithAltScreen(), tea.WithMouseCellMotion()}
}
