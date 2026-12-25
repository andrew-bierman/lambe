// SPDX-License-Identifier: GPL-3.0-or-later

package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unicode/utf8"
)

// ErrCommandNotStarted identifies a control command that never created a process.
var ErrCommandNotStarted = errors.New("control command never started")

// maxOutputTail bounds the output RunCommandTail returns.
const maxOutputTail = 1 << 20

// RunCommand runs a finite control command in its own process group, returning
// combined output. Cancellation and completion clean up remaining descendants.
// All output is held in memory, so that callers can parse it; use
// [RunCommandTail] for commands whose output is only shown.
func RunCommand(ctx context.Context, dir string, argv ...string) (string, error) {
	var output bytes.Buffer
	err := runCommand(ctx, dir, &output, argv)
	return output.String(), err
}

// RunCommandTail is RunCommand for commands that may print without limit. It
// keeps the last 1 MiB of output, marked "[truncated] " if anything was dropped.
func RunCommandTail(ctx context.Context, dir string, argv ...string) (string, error) {
	var output tailBuffer
	err := runCommand(ctx, dir, &output, argv)
	return output.String(), err
}

// tailBuffer is a writer that keeps the last maxOutputTail bytes.
type tailBuffer struct {
	buf     []byte
	dropped bool
}

// Write implements io.Writer.
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*maxOutputTail { // trim rarely, so that each byte moves about once
		t.trim()
	}
	return len(p), nil
}

func (t *tailBuffer) trim() {
	if excess := len(t.buf) - maxOutputTail; excess > 0 {
		t.buf = append(t.buf[:0], t.buf[excess:]...)
		t.dropped = true
	}
}

// String returns the kept output, starting on a whole character.
func (t *tailBuffer) String() string {
	t.trim()
	if !t.dropped {
		return string(t.buf)
	}
	start := 0
	for start < min(utf8.UTFMax, len(t.buf)) && !utf8.RuneStart(t.buf[start]) {
		start++
	}
	return "[truncated] " + string(t.buf[start:])
}

// WaitCommand waits for a control command, discarding its output.
func WaitCommand(ctx context.Context, dir string, argv ...string) error {
	return runCommand(ctx, dir, nil, argv)
}

func runCommand(ctx context.Context, dir string, output io.Writer, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("command argv is empty")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- callers supply validated operator configuration or fixed argv
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	kill := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = kill
	if output != nil {
		cmd.Stdout, cmd.Stderr = output, output
	}
	err := cmd.Run()
	if cmd.Process != nil {
		_ = kill()
	}
	if cmd.Process == nil && err != nil {
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		return fmt.Errorf("%w: %w", ErrCommandNotStarted, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	return err
}
