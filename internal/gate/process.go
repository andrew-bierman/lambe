package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// OsExec is the process-level ExecFunc. Of long output it keeps the end: a
// runaway command must not fill the daemon's memory until its timeout.
func OsExec(ctx context.Context, dir string, argv ...string) (string, error) {
	var out tailBuffer
	err := runProcess(ctx, dir, &out, &out, argv)
	return out.String(), exitFailure(err, argv, out.String())
}

// ghExec is the ExecFunc for gh queries. It returns stdout alone, because
// gh, or a version manager's shim for it, may write warnings to stderr that
// are no part of the JSON answer.
func ghExec(ctx context.Context, dir string, argv ...string) (string, error) {
	var out bytes.Buffer
	var diagnostics tailBuffer
	err := runProcess(ctx, dir, &out, &diagnostics, argv)
	return out.String(), exitFailure(err, argv, diagnostics.String())
}

// exitFailure converts a runProcess error to the ExecFunc contract.
func exitFailure(err error, argv []string, output string) error {
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr):
		return &ExitFailure{Code: exitErr.ExitCode(), Output: output}
	default:
		return fmt.Errorf("run %s: %w", argv[0], err)
	}
}

// runProcess runs argv in its own process group, which is gone when it
// returns. It is proc.RunCommand with the caller's writers.
func runProcess(ctx context.Context, dir string, stdout, stderr io.Writer, argv []string) error {
	return runProcessEnv(ctx, dir, nil, stdout, stderr, argv)
}

// runProcessEnv is runProcess with an explicit environment. A nil env inherits
// the current process environment.
func runProcessEnv(ctx context.Context, dir string, env []string, stdout, stderr io.Writer, argv []string) error {
	return runProcessEnvStdin(ctx, dir, env, nil, stdout, stderr, argv)
}

// runProcessEnvStdin runs argv in its own process group with optional stdin
// and explicit environment.
func runProcessEnvStdin(ctx context.Context, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- validated operator configuration or fixed argv
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, stdin, stdout, stderr
	if env != nil {
		cmd.Env = env
	}
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = time.Second // a descendant holding the pipe must not outlive the command
	cmd.Cancel = func() error { return proc.CancelGroup(cmd) }
	err := cmd.Start()
	if err == nil {
		release := proc.AttachGroup(cmd)
		defer release()
		err = cmd.Wait()
	}
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // the command itself succeeded
	}
	return err
}

// tailBuffer is a writer that remembers the last maxTail bytes.
type tailBuffer struct {
	buf     []byte
	dropped int
}

// maxTail leaves room for the omission note inside maxHubOutput.
const maxTail = maxHubOutput - 64

// Write implements io.Writer.
func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if excess := len(b.buf) - maxTail; excess > maxTail {
		b.buf = append(b.buf[:0], b.buf[excess:]...)
		b.dropped += excess
	}
	return len(p), nil
}

// String returns the kept output, saying how much came before it.
func (b *tailBuffer) String() string {
	cut := max(0, len(b.buf)-maxTail)
	if b.dropped+cut == 0 {
		return string(b.buf)
	}
	return fmt.Sprintf("[%d earlier bytes omitted]\n", b.dropped+cut) + strings.ToValidUTF8(string(b.buf[cut:]), "")
}
