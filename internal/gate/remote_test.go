package gate_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestShellGateRunsOnTheWorkspaceHost(t *testing.T) {
	unreachable := fmt.Errorf("ssh box: %w: refused", remote.ErrUnreachable)
	tests := []struct {
		name       string
		err        error
		noExecutor bool
		want       symphony.GateVerdict
		counted    bool // toward escalation
	}{
		{name: "green", want: symphony.GateGreen},
		{name: "red", err: &gate.ExitFailure{Code: 1, Output: "broken"}, want: symphony.GateRed},
		{name: "infrastructure", err: errors.New("timed out"), want: symphony.GateErr, counted: true},
		{name: "unreachable", err: unreachable, want: symphony.GateErr},
		{name: "no executor", noExecutor: true, want: symphony.GateErr, counted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFormula(t, dir, "tests", "type = \"shell\"\ncommand = \"go test\"")
			hub := newFakeHub()
			esc := gate.NewEscalator(newMemKV())
			esc.ErrorThreshold = 1
			r := gate.NewRunner(dir, hub, esc, "lambe@test", discardLog())
			r.CheckTimeout = 7 * time.Second
			r.Exec = func(context.Context, string, ...string) (string, error) {
				t.Error("gate ran on the wrong host")
				return "", nil
			}
			if !tt.noExecutor {
				r.Remote = func(host string) (gate.RemoteExecFunc, error) {
					return func(ctx context.Context, dir, command string, env []string, timeout time.Duration) (string, error) {
						if _, bounded := ctx.Deadline(); bounded {
							t.Error("a local deadline would cut off the host's own timeout")
						}
						got := fmt.Sprint(host, dir, command, env, timeout)
						if want := fmt.Sprint("box", "/remote/ws", "go test", []string{"LAMBE_ISSUE_ID=bd-gate-1"}, 7*time.Second); got != want {
							t.Errorf("ran %s, want %s", got, want)
						}
						return "ok", tt.err
					}, nil
				}
			}
			out, err := r.Evaluate(context.Background(), symphony.GateRequest{Issue: testIssue(), Attempt: 1, Host: "box", Workspace: "/remote/ws"})
			if out.Verdict != tt.want {
				t.Errorf("verdict = %v (%s), want %v", out.Verdict, out.Output, tt.want)
			}
			if lost := errors.Is(tt.err, remote.ErrUnreachable); (err != nil) != lost || errors.Is(err, remote.ErrUnreachable) != lost {
				t.Errorf("error = %v", err)
			}
			if tt.counted != (len(hub.needHuman) > 0) {
				t.Errorf("escalations = %v, want counted %v", hub.needHuman, tt.counted)
			}
			if tt.want == symphony.GateRed && !strings.Contains(out.Output, "broken") {
				t.Errorf("output = %q", out.Output)
			}
		})
	}
}
