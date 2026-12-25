package harness_test

import (
	"errors"
	"os/exec"
	"testing"

	"github.com/andrew-bierman/lambe/internal/harness"
)

func TestWithExitAddsOnlyAFailureStatus(t *testing.T) {
	cause := errors.New("stream ended")
	run := func(script string) error {
		return exec.CommandContext(t.Context(), "sh", "-c", script).Run() //nolint:gosec // G204: test scripts
	}
	tests := []struct {
		name string
		exit error
		want int // zero: err is returned unchanged
	}{
		{"failed", run("exit 255"), 255},
		{"clean", run("exit 0"), 0},
		{"killed", run("kill -KILL $$"), 0},
		{"not an exit", errors.New("wait failed"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := harness.WithExit(cause, tt.exit)
			if !errors.Is(got, cause) {
				t.Fatalf("lost the cause: %v", got)
			}
			var status *exec.ExitError
			if tt.want == 0 {
				if errors.As(got, &status) {
					t.Fatalf("error = %v, want it unchanged", got)
				}
				return
			}
			if !errors.As(got, &status) || status.ExitCode() != tt.want {
				t.Fatalf("error = %v, want status %d", got, tt.want)
			}
		})
	}
	if harness.WithExit(nil, run("exit 1")) != nil {
		t.Fatal("success became a failure")
	}
}
