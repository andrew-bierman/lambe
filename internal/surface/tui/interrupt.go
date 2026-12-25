package tui

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
)

// interrupts receives the SIGINTs that end the dashboard; nil without one.
var interrupts atomic.Pointer[chan os.Signal]

// SignalContext returns the context to run a dashboard with. SIGTERM and SIGINT
// cancel it, except for a SIGINT while an editor or shell has the terminal:
// Ctrl-C then reaches the whole foreground process group, but is meant for
// that program.
func SignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := signal.NotifyContext(parent, syscall.SIGTERM)
	received := make(chan os.Signal, 1)
	signal.Notify(received, os.Interrupt)
	interrupts.Store(&received)
	go func() {
		select {
		case <-received:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		interrupts.CompareAndSwap(&received, nil)
		signal.Stop(received)
		cancel()
	}
}

// foregroundCommand is a tea.ExecCommand that has the terminal, and Ctrl-C, to
// itself while it runs.
type foregroundCommand struct{ *exec.Cmd }

// runForeground suspends the dashboard while cmd runs.
func runForeground(cmd *exec.Cmd) tea.Cmd {
	return tea.Exec(foregroundCommand{cmd}, func(err error) tea.Msg { return commandResult{err: err} })
}

func (c foregroundCommand) SetStdin(r io.Reader)  { c.Stdin = r }
func (c foregroundCommand) SetStdout(w io.Writer) { c.Stdout = w }
func (c foregroundCommand) SetStderr(w io.Writer) { c.Stderr = w }

// Run runs the command and drops any SIGINT that arrives meanwhile.
func (c foregroundCommand) Run() error {
	received := interrupts.Load()
	if received == nil {
		return c.Cmd.Run()
	}
	// The signal stays handled, by a channel nobody reads: with the default
	// action it would kill lambe in the terminal state the program left, and
	// an ignored signal would be ignored by the child as well.
	dropped := make(chan os.Signal, 1)
	signal.Notify(dropped, os.Interrupt)
	defer signal.Stop(dropped)
	signal.Stop(*received)
	err := c.Cmd.Run()
	// Stop waits until signals that already arrived are delivered. Without
	// that, the Ctrl-C that ended the child could still end the dashboard.
	settled := make(chan os.Signal, 1)
	signal.Notify(settled, os.Interrupt)
	signal.Stop(settled)
	signal.Notify(*received, os.Interrupt)
	return err
}
