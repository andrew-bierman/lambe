//go:build linux

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// cliTerminal is a lambe process on its own pseudo-terminal.
type cliTerminal struct {
	*os.File
	t      *testing.T
	cmd    *exec.Cmd
	output chan []byte // closed when the process has exited
	seen   []byte      // output no waitFor has consumed yet
}

func cliStartOnTerminal(t *testing.T, env []string, args ...string) *cliTerminal {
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
	must(t, unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 120}))
	side, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	must(t, err)
	cmd := exec.Command(lambeBin, args...) // #nosec G204 -- binary built by this test
	cmd.Env = append(append(os.Environ(), "TERM=xterm-256color"), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = side, side, side
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	must(t, cmd.Start())
	_ = side.Close()
	c := &cliTerminal{File: terminal, t: t, cmd: cmd, output: make(chan []byte, 1024)}
	go func() {
		defer close(c.output)
		for {
			b := make([]byte, 4096)
			n, err := terminal.Read(b)
			if err != nil {
				return
			}
			c.output <- b[:n]
		}
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return c
}

// waitFor consumes the output up to and including text.
func (c *cliTerminal) waitFor(text string) {
	c.t.Helper()
	deadline := time.After(time.Minute)
	for {
		if _, rest, ok := bytes.Cut(c.seen, []byte(text)); ok {
			c.seen = rest
			return
		}
		select {
		case b, ok := <-c.output:
			if !ok {
				c.t.Fatalf("lambe exited before printing %q; last output %q", text, c.seen)
			}
			c.seen = append(c.seen, b...)
		case <-deadline:
			c.t.Fatalf("no %q; last output %q", text, c.seen)
		}
	}
}

// Ctrl-C in an editor reaches the whole foreground process group, lambe
// included. It belongs to the editor: the dashboard must come back, and must
// still end on a signal of its own.
func TestCLIInterruptInEditorKeepsTheDashboard(t *testing.T) {
	buildBinaries(t)
	dir := t.TempDir()
	editor := filepath.Join(dir, "editor.sh")
	must(t, os.WriteFile(editor, []byte("trap 'echo editor-interrupted; exit 0' INT\necho editor-ready\nread -r _\n"), 0o600))
	s := newCLIStore(t)
	cfg, _, err := loadConfig(s.config)
	must(t, err)
	run := storeRun("cli-1", "working")
	run.Workspace = dir
	writeStoreLive(t, cfg, daemon.LiveSnapshot{Runs: []daemon.LiveRun{run}})

	c := cliStartOnTerminal(t, []string{"EDITOR=/bin/sh " + editor}, "tui", "--config", s.config)
	c.waitFor("cli-1")
	for range 4 {
		_, err := c.WriteString("O")
		must(t, err)
		c.waitFor("editor-ready")
		_, err = c.WriteString("\x03")
		must(t, err)
		c.waitFor("editor-interrupted")
		c.waitFor("\x1b[?1049h") // the dashboard takes the screen again
	}
	must(t, c.cmd.Process.Signal(syscall.SIGINT))
	c.waitFor("\x1b[?1049l")  // and gives it back when it is interrupted itself
	for open := true; open; { // until it exits
		_, open = <-c.output
	}
	must(t, c.cmd.Wait())
}

// SIGTERM is how a client or service manager ends the server, not a failure.
func TestCLIMCPEndsCleanlyOnSignal(t *testing.T) {
	buildBinaries(t)
	s := newCLIStore(t)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		cmd := exec.Command(lambeBin, "mcp", "--config", s.config) // #nosec G204 -- binary built by this test
		var stderr strings.Builder
		cmd.Stderr = &stderr
		in, err := cmd.StdinPipe()
		must(t, err)
		out, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		_, err = io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`+"\n")
		must(t, err)
		if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			t.Fatalf("no reply to initialize: %v", err)
		}
		must(t, cmd.Process.Signal(sig))
		if err := cmd.Wait(); err != nil || strings.Contains(stderr.String(), "failed") {
			t.Errorf("%v: %v, stderr %q; want a clean exit", sig, err, stderr.String())
		}
	}
}
