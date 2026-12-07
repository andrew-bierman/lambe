package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestSymphonyWorkflowReloadKeepsBoundResources(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "WORKFLOW.md")
	const initial = `---
tracker:
  kind: command
  provider:
    command: [example-adapter, board-one]
  active_states: [Todo]
  terminal_states: [Done]
workspace:
  root: workspaces
---
Initial prompt
`
	if err := os.WriteFile(file, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	loader, err := symphony.NewLoader(file, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	startup := loader.Current()
	validate := symphonyReloadValidator(startup)
	if err := loader.SetValidator(validate); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		old, changed, want string
	}{
		{"kind: command", "kind: other", "restart"},
		{"board-one", "board-two", "restart"},
		{"  active_states:", "    secret_env: [QUEUE_TOKEN]\n  active_states:", "restart"},
		{"root: workspaces", "root: another-root", "restart"},
		{"terminal_states: [Done]", "terminal_states: [TODO]", "both active and terminal"},
		{"  terminal_states: [Done]\n", "", "needs active_states and terminal_states"},
	} {
		t.Run(tc.changed, func(t *testing.T) {
			body := strings.Replace(initial, tc.old, tc.changed, 1)
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := loader.Reload(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("reload error = %v, want %q", err, tc.want)
			}
			if got := loader.Current(); got != startup {
				t.Fatal("invalid reload published a new revision")
			}
		})
	}

	valid := strings.Replace(initial, "active_states: [Todo]", "active_states: [Doing]", 1)
	if err := os.WriteFile(file, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := loader.Current().TrackerActiveStates[0]; got != "Doing" {
		t.Fatalf("valid active-state edit was not published: %s", got)
	}

	// The file can change after the CLI selects resources and before the daemon loads it again.
	changed := strings.Replace(initial, "board-one", "board-two", 1)
	if err := os.WriteFile(file, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh, err := symphony.NewLoader(file, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.SetValidator(validate); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("startup resource mismatch was not rejected: %v", err)
	}
}
