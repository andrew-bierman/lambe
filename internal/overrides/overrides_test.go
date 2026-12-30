package overrides

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func testEnv(name string) (string, bool) {
	if name == "TOKEN" {
		return "s3cret", true
	}
	return "", false
}

func mustFile(t *testing.T, content string) *File {
	t.Helper()
	f, err := ParseFile([]byte(content), "/cfg", testEnv)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Each step removes the highest remaining layer and expects the next one.
func TestPrecedenceOrder(t *testing.T) {
	t.Parallel()
	flags, err := FromFlags([]string{"max_turns=1"}, "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := ParseLocal([]byte("max_turns: 9\nroles: {review: {max_turns: 8}}"), "/repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := symphony.ParseWorkflow([]byte("---\nharness: agy\n---\nx"), testEnv)
	if err != nil {
		t.Fatal(err)
	}
	front, err := FromWorkflow(wf, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	configured := "pi"
	base := []Layer{{"config", &Settings{Harness: &configured}}, {"WORKFLOW.md", front}}
	target := Target{Store: "api", Dir: "/work/shop", Role: "review"}
	user := mustFile(t, `
global: {max_turns: 7}
projects: {shop: {max_turns: 6, roles: {review: {max_turns: 3}}}}
stores: {api: {max_turns: 5, roles: {review: {max_turns: 2}}}}
roles: {review: {max_turns: 4}}
`)
	layers := Layers{Flags: flags, User: user, Local: local}
	steps := []struct {
		want   int
		from   string
		remove func()
	}{
		{1, "flags", func() { layers.Flags = nil }},
		{2, "overrides.yaml stores.api roles.review", func() { user.Stores["api"].Roles = nil }},
		{3, "overrides.yaml projects.shop roles.review", func() { user.Projects["shop"].Roles = nil }},
		{4, "overrides.yaml roles.review", func() { user.Roles = nil }},
		{5, "overrides.yaml stores.api", func() { user.Stores = nil }},
		{6, "overrides.yaml projects.shop", func() { user.Projects = nil }},
		{7, "overrides.yaml global", func() { user.Global = nil }},
		{8, ".lambe.local.yaml roles.review", func() { local.Roles = nil }},
		{9, ".lambe.local.yaml", func() { layers.Local = nil }},
	}
	for _, step := range steps {
		got, from := Merge(layers.Stack(target, base...))
		if got.MaxTurns == nil || *got.MaxTurns != step.want || from["max_turns"] != step.from {
			t.Fatalf("max_turns = %v from %q, want %d from %q", got.MaxTurns, from["max_turns"], step.want, step.from)
		}
		step.remove()
	}
	got, from := Merge(layers.Stack(target, base...))
	if got.MaxTurns != nil || *got.Harness != "agy" || from["harness"] != "WORKFLOW.md" {
		t.Fatalf("without overrides: %+v from %v, want WORKFLOW.md's harness", got, from)
	}
	if got, from = Merge(layers.Stack(target, base[0])); *got.Harness != "pi" || from["harness"] != "config" {
		t.Fatalf("without WORKFLOW.md: %+v from %v, want the configured default", got, from)
	}
}

func TestOtherTargetsAreNotAffected(t *testing.T) {
	t.Parallel()
	layers := Layers{User: mustFile(t, `
projects: {/work/shop: {model: by-path}, shop: {model: by-name}}
stores: {api: {harness: agy}}
roles: {review: {max_turns: 4}}
`)}
	if got, _ := Merge(layers.Stack(Target{Store: "web", Dir: "/work/blog"})); !reflect.DeepEqual(got, Settings{}) {
		t.Fatalf("unrelated target got %+v", got)
	}
	if got, _ := Merge(layers.Stack(Target{Dir: "/work/shop"})); got.Model == nil || *got.Model != "by-path" {
		t.Fatalf("a project path must beat a bare name, got %+v", got)
	}
	if got, _ := Merge(layers.Stack(Target{Dir: "/other/shop"})); got.Model == nil || *got.Model != "by-name" {
		t.Fatalf("a project name must match the directory name, got %+v", got)
	}
}

func TestRichFields(t *testing.T) {
	t.Parallel()
	f := mustFile(t, `
global:
  harness: claude
  model: opus
  fallback_harness: [agy, {harness: pi, model: openai/gpt}]
  max_turns: 3
  agent: {max_turns: 12, max_retry_backoff_ms: 2000}
  hooks: {before_run: make deps, after_run: "", timeout_ms: 5000}
  gates:
    check_timeout: 4m
    checks:
      - {name: tests, type: shell, command: 'test -n "$LAMBE_ISSUE_ID"'}
      - {type: "gh:pr", pr: 12}
  env: {API_TOKEN: "${TOKEN}", DEBUG: 1}
  supervisor: {silence_timeout: 5m, turn_timeout: 2h, probe_window: 30s, attempt_cap: 3}
`)
	s := *f.Global
	chain := s.Chain()
	want := []symphony.HarnessChoice{{Name: "claude", Model: "opus"}, {Name: "agy"}, {Name: "pi", Model: "openai/gpt"}}
	if !reflect.DeepEqual(chain, want) {
		t.Errorf("chain = %v, want %v", chain, want)
	}
	if *s.MaxTurns != 12 || *s.MaxRetryBackoff != 2*time.Second || *s.HookTimeout != 5*time.Second {
		t.Errorf("agent or hook settings: %+v", s)
	}
	if after, set := s.Hooks[symphony.HookAfterRun]; s.Hooks[symphony.HookBeforeRun] != "make deps" || !set || after != "" {
		t.Errorf("hooks = %q", s.Hooks)
	}
	if len(s.GateChecks) != 2 || s.GateChecks[0].Config.Command != `test -n "$LAMBE_ISSUE_ID"` ||
		!reflect.DeepEqual(s.GateChecks[1].Config, gate.Config{Kind: gate.KindGhPr, PR: "12"}) || *s.GateCheckTimeout != 4*time.Minute {
		t.Errorf("gates = %+v", s.GateChecks)
	}
	if !reflect.DeepEqual(s.Env, map[string]string{"API_TOKEN": "s3cret", "DEBUG": "1"}) {
		t.Errorf("env = %v", s.Env)
	}
	if *s.SilenceTimeout != 5*time.Minute || *s.TurnTimeout != 2*time.Hour || *s.ProbeWindow != 30*time.Second || *s.AttemptCap != 3 {
		t.Errorf("supervisor settings: %+v", s)
	}
}

func TestMergeRules(t *testing.T) {
	t.Parallel()
	low := mustFile(t, `global: {harness: claude, model: opus, fallback_harness: [agy], env: {A: 1, B: 1}, hooks: {before_run: a, after_run: b}, gates: {dir: gates}}`).Global
	high := mustFile(t, `global: {harness: agy, fallback_harness: [], env: {B: 2}, hooks: {before_run: ""}, gates: {checks: [{type: shell, command: "true"}]}}`).Global
	m, _ := Merge([]Layer{{"low", low}, {"high", high}})
	if m.Model != nil {
		t.Errorf("model %q outlived the harness it was chosen for", *m.Model)
	}
	if chain := m.Chain(); len(chain) != 1 || chain[0].Name != "agy" {
		t.Errorf("an empty fallback list must disable failover, got %v", chain)
	}
	if !reflect.DeepEqual(m.Env, map[string]string{"A": "1", "B": "2"}) || m.Hooks[symphony.HookBeforeRun] != "" || m.Hooks[symphony.HookAfterRun] != "b" {
		t.Errorf("env %v hooks %v", m.Env, m.Hooks)
	}
	if m.GateDir != nil || len(m.GateChecks) != 1 {
		t.Errorf("checks must replace dir: %+v", m)
	}
	if *low.GateDir != "/cfg/gates" || low.Env["B"] != "1" {
		t.Error("merging modified a source layer or left a relative path")
	}
	if m, _ := Merge([]Layer{{"low", low}, {"same", mustFile(t, `global: {harness: claude}`).Global}}); m.Model == nil {
		t.Error("restating the same harness must keep its model")
	}
}

func TestFallbackForms(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`"agy -> claude -> pi"`, `[agy, claude, pi]`, `"agy, claude, pi"`, `"agy → claude → pi"`} {
		s := mustFile(t, "global: {harness: agy, fallback_harness: "+text+"}").Global
		var names []string
		for _, c := range s.Chain() {
			names = append(names, c.Name)
		}
		// The active harness may lead the list; it is not tried twice.
		if strings.Join(names, " ") != "agy claude pi" {
			t.Errorf("%s: chain %v", text, names)
		}
	}
}

func TestInvalidSettingsAreNamed(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]string{
		"globl: {}":                                  `unknown key "globl"`,
		"global: {harnes: pi}":                       `unknown key "global.harnes"`,
		"global: {max_turns: 0}":                     "global.max_turns must be a positive integer",
		"global: {hooks: {before: x}}":               `unknown key "global.hooks.before"`,
		"global: {gates: {checks: []}}":              "non-empty list",
		"global: {gates: {checks: [{type: shell}]}}": "command is required",
		"global: {gates: {dir: a, checks: [{type: shell, command: x}]}}": "not both",
		"global: {env: {A: $NOPE}}":                                      "NOPE",
		"global: {env: {1A: x}}":                                         "not an environment variable name",
		"global: {supervisor: {turn_timeout: 5}}":                        "positive duration",
		"global: {supervisor: {tick_seconds: 5}}":                        `unknown key "global.supervisor.tick_seconds"`,
		"stores: {a: {roles: {r: {model: ''}}}}":                         "stores.a.roles.r.model",
		"global: {fallback_harness: 'agy -> -> pi'}":                     "empty harness name",
		"global: {fallback_harness: [{model: x}]}":                       "harness is required",
		"global: [": "yaml",
	} {
		if _, err := ParseFile([]byte(content), "/", testEnv); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", content, err, want)
		}
	}
	for _, pair := range []string{"harness", "=x", "harness.x=1", "nope=1", "env=1"} {
		if _, err := FromFlags([]string{pair}, "/", testEnv); err == nil {
			t.Errorf("flag %q was accepted", pair)
		}
	}
}

func TestFlagValues(t *testing.T) {
	t.Parallel()
	s, err := FromFlags([]string{"harness=claude", "harness=agy", "fallback_harness=[claude, pi]", "hooks.before_run=echo a: b # c", "env.X=a=b", "supervisor.turn_timeout=2h"}, "/", testEnv)
	if err != nil {
		t.Fatal(err)
	}
	if *s.Harness != "agy" || len(*s.Fallback) != 2 || s.Hooks[symphony.HookBeforeRun] != "echo a: b # c" || s.Env["X"] != "a=b" || *s.TurnTimeout != 2*time.Hour {
		t.Fatalf("flags = %+v", s)
	}
}

// The set applies valid edits, keeps the last good copy through a bad one,
// and treats a deleted file as no overrides.
func TestHotReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "overrides.yaml")
	repo := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	set, err := Load(Options{UserPath: path, RepoDir: repo, Env: testEnv, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := set.SetValidator(func(l Layers) error {
		m, _ := Merge(l.Stack(Target{}))
		if m.Harness != nil && *m.Harness == "bogus" {
			return os.ErrInvalid
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		set.Refresh()
		got := ""
		if m, _ := Merge(set.Layers().Stack(Target{})); m.Harness != nil {
			got = *m.Harness
		}
		if got != want {
			t.Fatalf("harness = %q, want %q\n%s", got, want, logs.String())
		}
	}
	expect("")
	write(path, "global: {harness: claude}")
	expect("claude")
	write(path, "global: {harness: [")
	expect("claude")
	expect("claude")
	if n := strings.Count(logs.String(), "keeping last-good"); n != 1 {
		t.Fatalf("one bad edit logged %d times", n)
	}
	write(path, "global: {harness: bogus}")
	expect("claude")
	write(path, "global: {harness: agy}")
	expect("agy")
	local := filepath.Join(repo, LocalFileName)
	write(local, "harness: pi")
	expect("agy")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	expect("pi")
	if err := os.Chmod(local, 0o666); err != nil { // #nosec G302 -- the unsafe mode is the case under test
		t.Fatal(err)
	}
	write(local, "harness: claude")
	expect("pi")
	if !strings.Contains(logs.String(), "group/world-writable") {
		t.Fatalf("unsafe repository file was not reported:\n%s", logs.String())
	}
}

// An edit refused as a whole applies once another source makes it valid.
func TestRejectedEditIsRetried(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "overrides.yaml")
	var logs bytes.Buffer
	set, err := Load(Options{UserPath: path, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	if err := set.SetValidator(func(Layers) error {
		if blocked {
			return os.ErrInvalid
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	blocked = true
	if err := os.WriteFile(path, []byte("global: {max_turns: 2}"), 0o600); err != nil {
		t.Fatal(err)
	}
	set.Refresh()
	set.Refresh()
	if n := strings.Count(logs.String(), "keeping last-good"); n != 1 || set.Layers().User != nil {
		t.Fatalf("rejected edit logged %d times, served %+v", n, set.Layers().User)
	}
	blocked = false
	set.Refresh()
	if set.Layers().User == nil {
		t.Fatal("the edit was not retried after it became valid")
	}
}

func TestInvalidFileFailsStartup(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "overrides.yaml")
	if err := os.WriteFile(path, []byte("nope: 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{UserPath: path}); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Load = %v, want an error naming %s", err, path)
	}
}

func TestMatchProjectBareNameSymlinkAndEmptyMap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	realDir := filepath.Join(root, "real-name")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "alias-name")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	// Empty project map short-circuits cleanly.
	if k, s := matchProject(nil, linkDir); k != "" || s != nil {
		t.Fatalf("matchProject(nil) = (%q, %v), want empty", k, s)
	}

	// Bare-name fast path matches symlink basename first, then resolved basename.
	aliasScope := &Scope{Settings: &Settings{}}
	realScope := &Scope{Settings: &Settings{}}
	if k, s := matchProject(map[string]*Scope{"alias-name": aliasScope, "real-name": realScope}, linkDir); k != "alias-name" || s != aliasScope {
		t.Fatalf("bare symlink match = (%q, %v), want alias-name", k, s)
	}
	if k, s := matchProject(map[string]*Scope{"real-name": realScope}, linkDir); k != "real-name" || s != realScope {
		t.Fatalf("bare symlink fallback = (%q, %v), want real-name", k, s)
	}
}
