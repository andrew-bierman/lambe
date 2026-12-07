package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNamedHarnessAndGitIdentity(t *testing.T) {
	path := writeTemp(t, `
harness: review
harnesses:
  - name: review
    driver: acp
    command: [./bin/adapter, "arg with spaces"]
    env: ["MODE=review=audit"]
  - name: local-pi
    driver: pi
workflows:
  - name: development
    path: ./dev/WORKFLOW.md
    label: development
    harness: local-pi
git:
  name: Lambe Agent
  email: file@example.com
`)
	cfg, err := Load(Options{File: path, Env: []string{"LAMBE_GIT_EMAIL=agent@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profile(cfg.HarnessFor([]string{"other"}))
	if p.Driver != "acp" ||
		!slices.Equal(p.Command, []string{filepath.Join(filepath.Dir(path), "bin", "adapter"), "arg with spaces"}) ||
		!slices.Equal(p.Env, []string{"MODE=review=audit"}) {
		t.Fatalf("default harness profile = %+v", p)
	}
	if got := cfg.HarnessFor([]string{"development"}); got != "local-pi" || cfg.Profile(got).Driver != "pi" {
		t.Fatalf("workflow picked %q", got)
	}
	if want := (GitIdentity{Name: "Lambe Agent", Email: "agent@example.com"}); cfg.Git != want {
		t.Fatalf("git identity = %+v, want %+v", cfg.Git, want)
	}
}

func TestHarnessProfileValidation(t *testing.T) {
	for _, tc := range []struct {
		config string
		want   string
	}{
		{`harnesses: [{name: pi, driver: pi}]`, ".name"},
		{`harnesses: [{name: a, driver: pi}, {name: a, driver: acp}]`, "duplicate harness"},
		{`harnesses: [{name: a, driver: x}]`, "driver must be"},
		{`harnesses: [{name: a, driver: acp, env: [BAD]}]`, "env[0]"},
		{`harnesses: [{name: a, driver: acp, command: []}]`, ".command"},
		{`git: {name: "bad\0name"}`, "git.name"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			_, err := Load(Options{File: writeTemp(t, tc.config), Env: []string{}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
