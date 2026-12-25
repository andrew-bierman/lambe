package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func symphonyConfigFixture(t *testing.T, kind, provider, extra string) *symphony.Workflow {
	t.Helper()
	wf, err := symphony.ParseWorkflow([]byte("---\ntracker:\n  kind: "+kind+"\n  provider: "+provider+
		"\n  active_states: [Todo]\n  terminal_states: [Done]\n"+extra+"\n---\nwork"), symphony.OSEnv)
	must(t, err)
	return wf
}

// §17.1: ~ and $VAR expansion work for workspace.root, and relative paths
// resolve from the directory that holds WORKFLOW.md.
func TestSymphonyWorkspaceRootExpansion(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CONF_ABSOLUTE", filepath.Join(home, "absolute"))
	t.Setenv("CONF_TILDE", "~/from-env")
	for root, want := range map[string]string{
		`"~"`:                       home,
		"~/runs":                    filepath.Join(home, "runs"),
		"$CONF_ABSOLUTE":            filepath.Join(home, "absolute"),
		"${CONF_ABSOLUTE}/nested":   filepath.Join(home, "absolute", "nested"),
		"$CONF_TILDE":               filepath.Join(home, "from-env"),
		`"${CONF_UNSET:-~/backup}"`: filepath.Join(home, "backup"),
		"runs/../work":              filepath.Join(dir, "work"),
		"nested/~/work":             filepath.Join(dir, "nested", "~", "work"),
	} {
		wf := symphonyConfigFixture(t, "command", "{command: [/bin/true]}", "workspace:\n  root: "+root)
		_, got, err := symphonySettings(wf, dir)
		if err != nil || got != want {
			t.Errorf("workspace.root %s = %q, %v, want %q", root, got, err, want)
		}
	}
}

// §17.1: tracker.kind must name a supported adapter, and that adapter
// validates tracker.provider.
func TestSymphonyTrackerValidation(t *testing.T) {
	for _, tc := range []struct{ name, kind, provider, want string }{
		{"supported", "command", "{command: [/bin/true], adapter_owned: {any: thing}}", ""},
		{"unsupported kind", "linear", "{command: [/bin/true]}", "tracker.kind must be command"},
		{"missing kind", "null", "{command: [/bin/true]}", "tracker.kind must be command"},
		{"missing provider", "command", "null", "tracker.provider.command must be a non-empty argument list"},
		{"command is a string", "command", "{command: /bin/true}", "tracker.provider.command must be a non-empty argument list"},
		{"argument is a number", "command", "{command: [/bin/true, 1]}", "tracker.provider.command[1] must be a string"},
		{"blank cwd", "command", "{command: [/bin/true], cwd: ' '}", "tracker.provider.cwd must be a non-empty path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := symphonySettings(symphonyConfigFixture(t, tc.kind, tc.provider, ""), t.TempDir())
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
