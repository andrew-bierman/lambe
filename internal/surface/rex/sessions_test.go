package rex

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// fakeClient scripts Client responses for tests.
type fakeClient struct {
	createResp string
	createErr  error
	created    []SessionRequest
	listResp   string
	listErr    error
}

func (f *fakeClient) CreateSession(_ context.Context, req SessionRequest) (Session, error) {
	f.created = append(f.created, req)
	if f.createErr != nil {
		return Session{}, f.createErr
	}
	var s Session
	if err := json.Unmarshal([]byte(f.createResp), &s); err != nil {
		return Session{}, err
	}
	return s, nil
}

func (f *fakeClient) ListSessions(_ context.Context) ([]Session, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []Session
	if err := json.Unmarshal([]byte(f.listResp), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func TestClientInterfaceSatisfied(_ *testing.T) {
	var _ Client = (*fakeClient)(nil)
	var _ Client = (*ShellClient)(nil)
}

func TestShellClientCreateSession(t *testing.T) {
	var gotName string
	var gotArgs []string
	sc := NewShellClient(func(_ context.Context, name string, args ...string) (string, int, error) {
		gotName, gotArgs = name, args
		return `{"session_id":"ses-7"}`, 0, nil
	})
	s, err := sc.CreateSession(context.Background(), SessionRequest{
		Name:   "issues",
		Labels: map[string]string{"app": "lambe", "role": "issues"},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if s.ID != "ses-7" {
		t.Errorf("session id = %q, want ses-7", s.ID)
	}
	if gotName != "rex" {
		t.Errorf("command = %q, want rex", gotName)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"new", "issues", "--json"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
}

// failingRex is a CommandRunner with the same result shape as the daemon's
// os/exec runner: a non-zero exit is both a code and an *exec.ExitError.
func failingRex(ctx context.Context, _ string, _ ...string) (string, int, error) {
	out, err := exec.CommandContext(ctx, "sh", "-c", "echo no server >&2; exit 3").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode(), err
	}
	return string(out), 0, err
}

func TestShellClientNonZeroExit(t *testing.T) {
	tests := []struct {
		name string
		run  CommandRunner
		want []string
	}{
		{
			name: "code without an error reports stdout",
			run: func(context.Context, string, ...string) (string, int, error) {
				return "boom", 3, nil
			},
			want: []string{"exit 3", "boom"},
		},
		{
			name: "exec exit error reports the code and stderr",
			run:  failingRex,
			want: []string{"exit 3", "no server"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewShellClient(tt.run).ListSessions(context.Background())
			if err == nil {
				t.Fatal("ListSessions should fail on non-zero exit")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
		})
	}
}

// TestShellClientNeverAutostartsAServer pins the argv for both calls: lambe
// uses a running Rex server and must never launch one.
func TestShellClientNeverAutostartsAServer(t *testing.T) {
	var calls [][]string
	sc := NewShellClient(func(_ context.Context, name string, args ...string) (string, int, error) {
		calls = append(calls, append([]string{name}, args...))
		if args[1] == "ls" {
			return `{"sessions":[{"session_id":"s-1","label":"lambe-issues"}]}`, 0, nil
		}
		return `{"session_id":"s-2"}`, 0, nil
	})
	sessions, err := sc.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0] != (Session{ID: "s-1", Name: "lambe-issues"}) {
		t.Fatalf("ListSessions = %+v, %v", sessions, err)
	}
	created, err := sc.CreateSession(context.Background(), SessionRequest{Name: "lambe-issues"})
	if err != nil || created.ID != "s-2" {
		t.Fatalf("CreateSession = %+v, %v", created, err)
	}
	want := [][]string{
		{"rex", "--autostart=false", "ls", "--json"},
		{"rex", "--autostart=false", "new", "lambe-issues", "--json"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("rex argv = %v, want %v", calls, want)
	}
}
