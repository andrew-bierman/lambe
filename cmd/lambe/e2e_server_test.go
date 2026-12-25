//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// serverPTY opens a pseudo-terminal of 80x24 cells.
func serverPTY(t *testing.T) (terminal, side *os.File) {
	t.Helper()
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	fd := int(terminal.Fd()) // #nosec G115 -- a file descriptor fits int
	must(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0))
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	must(t, err)
	must(t, unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}))
	side, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	must(t, err)
	return terminal, side
}

// TestE2ECommandsDoNotQueryTheTerminal runs a plain command on a terminal
// that answers nothing. Bubble Tea's init function used to ask every command's
// terminal for its colors and hold the command up for five seconds.
func TestE2ECommandsDoNotQueryTheTerminal(t *testing.T) {
	t.Parallel()
	buildBinaries(t)
	terminal, side := serverPTY(t)
	cmd := exec.Command(lambeBin, "version") // #nosec G204 -- binary built by this test
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = side, side, side
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	must(t, cmd.Start())
	_ = side.Close()
	var out bytes.Buffer
	_, _ = io.Copy(&out, terminal) // ends with EIO when the command exits
	must(t, cmd.Wait())
	if got := out.String(); !strings.HasPrefix(got, "lambe ") || strings.Contains(got, "\x1b") {
		t.Fatalf("lambe version printed %q, want plain text", got)
	}
}
