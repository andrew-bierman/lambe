package daemon

import (
	"os/exec"
	"slices"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
)

func TestAgentEnvironment(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "Inherited Author")
	t.Setenv("GIT_COMMITTER_EMAIL", "inherited@example.com")
	for _, tc := range []struct {
		name     string
		identity config.GitIdentity
		extra    []string
		want     []string
	}{
		{
			name: "inherits Git identity",
			want: []string{"GIT_AUTHOR_NAME=Inherited Author", "GIT_COMMITTER_EMAIL=inherited@example.com"},
		},
		{
			name:     "overrides both author and committer",
			identity: config.GitIdentity{Name: "Lambe Agent", Email: "agent@example.com"},
			want: []string{
				"GIT_AUTHOR_NAME=Lambe Agent",
				"GIT_COMMITTER_NAME=Lambe Agent",
				"GIT_AUTHOR_EMAIL=agent@example.com",
				"GIT_COMMITTER_EMAIL=agent@example.com",
			},
		},
		{
			name:     "profile overrides Git identity",
			identity: config.GitIdentity{Email: "default@example.com"},
			extra:    []string{"GIT_AUTHOR_EMAIL=profile@example.com"},
			want:     []string{"GIT_AUTHOR_EMAIL=profile@example.com", "GIT_COMMITTER_EMAIL=default@example.com"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := append([]string{"WORK_MODE=audit", "LAMBE_DEPTH=0"}, tc.extra...)
			cmd := exec.Cmd{Env: agentEnvironment(overrides, tc.identity)}
			env := cmd.Environ()
			for _, want := range append(tc.want, "WORK_MODE=audit", "LAMBE_DEPTH=1") {
				if !slices.Contains(env, want) {
					t.Errorf("child environment does not contain %q", want)
				}
			}
		})
	}
}

func TestNamedHarnessResolvesCommandAndThreadBackend(t *testing.T) {
	cfg := &config.Config{
		Harness: "review",
		HarnessProfiles: map[string]config.HarnessProfile{
			"review": {Driver: "acp", Command: []string{"adapter", "--version=1"}},
		},
	}
	argv, err := HarnessCommand(cfg)
	if err != nil || !slices.Equal(argv, []string{"adapter", "--version=1"}) {
		t.Fatalf("command = %v, %v", argv, err)
	}
	previous := backendKey("review", cfg)
	cfg.HarnessProfiles["review"] = config.HarnessProfile{Driver: "pi", Command: argv}
	if current := backendKey("review", cfg); current == previous {
		t.Fatalf("thread backend key did not change when the protocol changed: %s", current)
	}
}
