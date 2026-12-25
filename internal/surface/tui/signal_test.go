//go:build unix

package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// busyModel holds the event loop in one update until it is released, like a
// slow frame or an editor that suspends the dashboard.
type busyModel struct{ entered, release chan struct{} }

type busyMsg struct{}

func (busyModel) Init() tea.Cmd { return func() tea.Msg { return busyMsg{} } }
func (busyModel) View() string  { return "" }

func (m busyModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(busyMsg); ok {
		close(m.entered)
		<-m.release
	}
	return m, nil
}

// TestSignalWhileBusyEndsTheDashboard pins that one signal ends the program
// even when the loop is busy as it arrives. The caller's context reports the
// signal; a second handler inside Bubble Tea would wait forever to deliver it
// to a loop that the context has already ended. Which one wins is random, so
// the test tries several times.
func TestSignalWhileBusyEndsTheDashboard(t *testing.T) {
	received := make(chan os.Signal, 1)
	signal.Notify(received, syscall.SIGTERM)
	defer signal.Stop(received)
	for try := range 12 {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		m := busyModel{make(chan struct{}), make(chan struct{})}
		p := tea.NewProgram(m, append(programOptions(ctx), tea.WithInput(nil), tea.WithOutput(io.Discard))...)
		done := make(chan error, 1)
		go func() {
			_, err := p.Run()
			done <- err
		}()
		<-m.entered
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		<-received
		<-ctx.Done()
		close(m.release)
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("try %d: Run = %v, want the context's cancellation", try, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("try %d: the program did not end after SIGTERM", try)
		}
		cancel()
	}
}
