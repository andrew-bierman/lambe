package symphony

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// confLog is a log sink that a watcher goroutine and a test can share.
type confLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *confLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *confLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func confLogger() (*confLog, *slog.Logger) {
	out := &confLog{}
	return out, slog.New(slog.NewTextHandler(out, nil))
}

func confEventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// confReplace swaps the file in one step, as editors do, so a reload can never
// observe a half-written file.
func confReplace(t *testing.T, path, content string) {
	t.Helper()
	next := path + ".next"
	writeWorkflow(t, next, content)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

// §17.1: missing WORKFLOW.md, invalid YAML and non-map front matter return
// typed errors. A bad value in a well-formed file is in none of the classes.
func TestConformanceWorkflowTypedErrors(t *testing.T) {
	t.Parallel()
	classes := []error{ErrMissingWorkflowFile, ErrWorkflowParse, ErrFrontMatterNotMap}
	for _, tc := range []struct {
		name, content string
		missing       bool
		want          error
	}{
		{name: "missing file", missing: true, want: ErrMissingWorkflowFile},
		{name: "invalid YAML", content: "---\npolling: [\n---\nbody", want: ErrWorkflowParse},
		{name: "duplicate key", content: "---\npolling: {}\npolling: {}\n---\nbody", want: ErrWorkflowParse},
		{name: "unterminated front matter", content: "---\npolling: {}\nbody", want: ErrWorkflowParse},
		{name: "list front matter", content: "---\n- polling\n---\nbody", want: ErrFrontMatterNotMap},
		{name: "string front matter", content: "---\npolling\n---\nbody", want: ErrFrontMatterNotMap},
		{name: "number front matter", content: "---\n42\n---\nbody", want: ErrFrontMatterNotMap},
		{name: "invalid value", content: "---\nagent: {max_turns: 0}\n---\nbody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "WORKFLOW.md")
			if !tc.missing {
				writeWorkflow(t, path, tc.content)
			}
			loader, err := NewLoader(path, fixedEnv(nil), nil)
			if err == nil || loader != nil {
				t.Fatalf("loader = %v, error = %v, want a failure", loader, err)
			}
			for _, class := range classes {
				if got, want := errors.Is(err, class), errors.Is(class, tc.want); got != want {
					t.Errorf("errors.Is(%q, %v) = %v, want %v", err, class, got, want)
				}
			}
			if tc.missing && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%v does not carry the cause", err)
			}
		})
	}
}

// §17.1: config defaults apply when OPTIONAL values are missing. A key left
// empty in YAML is null, which is missing too.
func TestConformanceWorkflowDefaults(t *testing.T) {
	t.Parallel()
	for name, front := range map[string]string{
		"no front matter":      "",
		"empty front matter":   "---\n---\n",
		"only comments":        "---\n# polling:\n---\n",
		"empty objects":        "---\ntracker: {}\npolling: {}\nworkspace: {}\nhooks: {}\nagent: {}\ncodex: {}\n---\n",
		"empty sections":       "---\ntracker:\npolling:\nworkspace:\nhooks:\nagent:\ncodex:\n---\n",
		"unknown top-level":    "---\nserver: {port: 1}\nfuture: [1, 2]\n---\n",
		"null legacy settings": "---\nmax_turns:\nhook_timeout_ms:\n---\n",
		"null fields": `---
tracker: {kind: null, provider: null, required_labels: null, active_states: null, terminal_states: null}
polling: {interval_ms: null}
workspace: {root: null}
hooks: {after_create: null, before_run: null, after_run: null, before_remove: null, timeout_ms: null}
agent: {max_concurrent_agents: null, max_turns: null, max_retry_backoff_ms: null, max_concurrent_agents_by_state: null}
codex: {command: null, approval_policy: null, thread_sandbox: null, turn_sandbox_policy: null, turn_timeout_ms: null, read_timeout_ms: null, stall_timeout_ms: null}
---
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseWorkflow([]byte(front+"Do the work."), fixedEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			want := &Workflow{
				Hooks: map[HookName]string{}, PromptBody: "Do the work.",
				MaxTurns: 20, MaxConcurrentAgents: 10, MaxRetryBackoff: 5 * time.Minute,
				HookTimeout: time.Minute, PollInterval: 30 * time.Second,
				CodexCommand: "codex app-server", CodexReadTimeout: 5 * time.Second,
				CodexTurnTimeout: time.Hour, CodexStallTimeout: 5 * time.Minute,
				Revision: got.Revision,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("workflow = %+v\nwant       %+v", got, want)
			}
		})
	}
}

// §5.2: front matter is recognized whatever the editor's line endings, byte
// order mark or trailing blanks. Missing it would turn configuration into
// prompt text and run with defaults.
func TestConformanceWorkflowFrontMatterEncodings(t *testing.T) {
	t.Parallel()
	const file = "---\nagent: {max_turns: 3}\nhooks:\n  before_run: |\n    one\n    two\n---\n\nLine one\nLine two"
	for name, content := range map[string]string{
		"LF":              file,
		"CRLF":            strings.ReplaceAll(file, "\n", "\r\n"),
		"BOM":             "\ufeff" + file,
		"BOM and CRLF":    "\ufeff" + strings.ReplaceAll(file, "\n", "\r\n"),
		"trailing blanks": strings.ReplaceAll(file, "---\n", "--- \t\n"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wf, err := ParseWorkflow([]byte(content), fixedEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			if wf.MaxTurns != 3 || wf.Hooks[HookBeforeRun] != "one\ntwo" || wf.PromptBody != "Line one\nLine two" {
				t.Fatalf("max_turns = %d, before_run = %q, body = %q", wf.MaxTurns, wf.Hooks[HookBeforeRun], wf.PromptBody)
			}
		})
	}
	wf, err := ParseWorkflow([]byte("\ufeffPrompt only\n---\nnot front matter"), fixedEnv(nil))
	if err != nil || wf.PromptBody != "Prompt only\n---\nnot front matter" {
		t.Fatalf("file without front matter = %+v, %v", wf, err)
	}
}

// §17.1: codex.command is preserved as a shell command string. The launching
// shell owns its variables, quoting and substitutions.
func TestConformanceWorkflowPreservesCodexCommand(t *testing.T) {
	t.Parallel()
	for _, command := range []string{
		`codex app-server --config "$HOME/codex.toml"`,
		`for p in a b; do echo "$p"; done; exec codex app-server`,
		`CODEX_HOME=${CODEX_HOME:-~/.codex} codex app-server --note '$NOT_A_VARIABLE' $(date +%s)`,
	} {
		quoted, err := json.Marshal(command)
		if err != nil {
			t.Fatal(err)
		}
		wf, err := ParseWorkflow([]byte("---\ncodex: {command: "+string(quoted)+"}\n---\nwork"), fixedEnv(map[string]string{"HOME": "/daemon/home"}))
		if err != nil {
			t.Errorf("%s: %v", command, err)
		} else if wf.CodexCommand != command {
			t.Errorf("command = %s\nwant      %s", wf.CodexCommand, command)
		}
	}
}

// §17.1: tracker.provider preserves adapter-owned keys, and $VAR resolution
// reaches adapter values and paths.
func TestConformanceWorkflowProviderAndEnvironment(t *testing.T) {
	t.Parallel()
	wf, err := ParseWorkflow([]byte(`---
tracker:
  kind: command
  provider:
    endpoint: https://${BOARD_HOST}/api
    empty_value: null
    nested: {scopes: ["$SCOPE", literal], depth: 2, on: true}
workspace: {root: $WORK_ROOT/symphony}
---
work`), fixedEnv(map[string]string{"BOARD_HOST": "board.invalid", "SCOPE": "team-$RAW", "WORK_ROOT": "~/runs"}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"endpoint": "https://board.invalid/api", "empty_value": nil,
		"nested": map[string]any{"scopes": []any{"team-$RAW", "literal"}, "depth": 2, "on": true},
	}
	if !reflect.DeepEqual(wf.TrackerProvider, want) {
		t.Errorf("provider = %#v\nwant       %#v", wf.TrackerProvider, want)
	}
	if wf.WorkspaceRoot != "~/runs/symphony" {
		t.Errorf("workspace root = %q", wf.WorkspaceRoot)
	}
	if _, err := ParseWorkflow([]byte("---\nworkspace: {root: $WORK_ROOT}\n---\nwork"), fixedEnv(map[string]string{"WORK_ROOT": ""})); err == nil {
		t.Error("an empty workspace root from the environment was accepted")
	}
}

// §17.1: the per-state concurrency map normalizes state names and ignores
// invalid values without losing the valid entries beside them.
func TestConformanceWorkflowPerStateConcurrency(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, value string
		want        map[string]int
	}{
		{"trim and lowercase", `{"  In Progress ": 2, TODO: 1}`, map[string]int{"in progress": 2, "todo": 1}},
		{"invalid values", `{Zero: 0, Negative: -2, Word: many, Fraction: 1.5, Null: null, List: [1], Bool: true, Valid: 4}`, map[string]int{"valid": 4}},
		{"blank state", `{"  ": 3, Valid: 4}`, map[string]int{"valid": 4}},
		{"spellings of one state use the lowest cap", `{Doing: 5, " doing": 2, DOING: 0}`, map[string]int{"doing": 2}},
		{"unquoted numeric state", `{42: 3, Todo: 1}`, map[string]int{"42": 3, "todo": 1}},
		{"not a map", `[Todo]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wf, err := ParseWorkflow([]byte("---\nagent:\n  max_concurrent_agents_by_state: "+tc.value+"\n---\nwork"), fixedEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(wf.MaxConcurrentAgentsByState, tc.want) {
				t.Fatalf("limits = %v, want %v", wf.MaxConcurrentAgentsByState, tc.want)
			}
		})
	}
}

// §17.1: rendering fails on unknown variables and filters wherever Liquid
// evaluates an expression, not only in a plain output tag.
func TestConformancePromptStrictEverywhere(t *testing.T) {
	t.Parallel()
	issue := tracker.Issue{
		ID: "opaque", Identifier: "WORK-1", Title: "Title", State: "Todo", Labels: []string{"infra"},
		BlockedBy: []tracker.BlockerRef{{Identifier: "WORK-2"}},
		NativeRef: map[string]json.RawMessage{"ticket": json.RawMessage(`{"key":"P-1"}`)},
	}
	for _, body := range []string{
		"{% if missing %}a{% else %}b{% endif %}",
		"{% if issue.missing %}a{% else %}b{% endif %}",
		"{% unless issue.missing %}a{% endunless %}",
		"{% if issue.title == missing %}a{% endif %}",
		"{% case issue.missing %}{% when 1 %}a{% endcase %}",
		"{% for label in issue.missing %}a{% endfor %}",
		"{% assign copy = issue.missing %}a",
		"{{ issue.title | append: issue.missing }}",
		"{{ issue['missing'] }}",
		"{{ issue.description.missing }}",
		"{{ issue.native_ref.ticket.missing }}",
		"{% for blocker in issue.blocked_by %}{{ blocker.missing }}{% endfor %}",
		"{% if issue.title | missing_filter %}a{% endif %}",
		"{% assign copy = issue.title | missing_filter %}a",
		"{% for label in issue.labels %}{{ label | upcase | missing_filter }}{% endfor %}",
	} {
		out, err := RenderSymphonyPrompt(body, issue, nil)
		if out != "" || err == nil || !strings.Contains(err.Error(), "template_render_error") {
			t.Errorf("%s = %q, %v, want template_render_error", body, out, err)
		}
	}
}

// §5.2: the prompt body is trimmed before use.
func TestConformancePromptBodyIsTrimmed(t *testing.T) {
	t.Parallel()
	wf, err := ParseWorkflow([]byte("---\n---\n\n  \n  Work on {{ issue.identifier }}.\n\n  Then stop.\n\n"), fixedEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	out, err := RenderSymphonyPrompt(wf.PromptBody, tracker.Issue{Identifier: "WORK-1"}, nil)
	if want := "Work on WORK-1.\n\n  Then stop."; err != nil || out != want {
		t.Fatalf("prompt = %q, %v, want %q", out, err, want)
	}
}

// §17.1: an invalid reload keeps the last known good configuration and emits
// an operator-visible error, whatever makes it invalid.
func TestConformanceReloadKeepsLastGoodAndReports(t *testing.T) {
	t.Parallel()
	const valid = "---\nagent: {max_turns: 4}\n---\nfirst"
	for _, tc := range []struct {
		name, content string
		remove        bool
		class         error
		logged        string
	}{
		{name: "file removed", remove: true, class: ErrMissingWorkflowFile, logged: "missing_workflow_file"},
		{name: "invalid YAML", content: "---\nagent: {\n---\nsecond", class: ErrWorkflowParse, logged: "workflow_parse_error"},
		{name: "front matter is a list", content: "---\n- agent\n---\nsecond", class: ErrFrontMatterNotMap, logged: "workflow_front_matter_not_a_map"},
		{name: "invalid value", content: "---\nagent: {max_turns: 0}\n---\nsecond", logged: "agent.max_turns"},
		{name: "unset variable", content: "---\nworkspace: {root: $CONF_UNSET}\n---\nsecond", logged: "CONF_UNSET"},
		{name: "rejected by the validator", content: "---\nagent: {max_turns: 9}\n---\nsecond", logged: "nine turns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "WORKFLOW.md")
			writeWorkflow(t, path, valid)
			out, log := confLogger()
			loader, err := NewLoader(path, fixedEnv(nil), log)
			if err != nil {
				t.Fatal(err)
			}
			if err := loader.SetValidator(func(wf *Workflow) error {
				if wf.MaxTurns == 9 {
					return errors.New("nine turns")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			good := loader.Current()
			if tc.remove {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeWorkflow(t, path, tc.content)
			}
			err = loader.Reload()
			if err == nil || tc.class != nil && !errors.Is(err, tc.class) {
				t.Fatalf("reload error = %v, want %v", err, tc.class)
			}
			if loader.Current() != good {
				t.Fatalf("invalid reload replaced the workflow: %+v", loader.Current())
			}
			if got := out.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, tc.logged) {
				t.Fatalf("log = %q, want an error naming %q", got, tc.logged)
			}
			writeWorkflow(t, path, "---\nagent: {max_turns: 5}\n---\nthird")
			if err := loader.Reload(); err != nil || loader.Current().MaxTurns != 5 || loader.Current().PromptBody != "third" {
				t.Fatalf("recovery = %+v, %v", loader.Current(), err)
			}
		})
	}
}

// §17.1: changes are detected and re-applied without restart. The watcher
// survives an invalid edit and the file being removed and created again.
func TestConformanceWatchRecoversFromInvalidAndRemovedFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	writeWorkflow(t, path, "first")
	out, log := confLogger()
	loader, err := NewLoader(path, fixedEnv(nil), log)
	if err != nil {
		t.Fatal(err)
	}
	serving := func(body string) func() bool {
		return func() bool { return loader.Current().PromptBody == body }
	}
	// An edit between the load and the watch must be picked up too. Seeing it
	// also proves that the watch is armed.
	confReplace(t, path, "armed")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- loader.Watch(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watch: %v", err)
		}
	})
	confEventually(t, "the edit made before the watch", serving("armed"))

	confReplace(t, path, "---\n- not a map\n---\ninvalid")
	confEventually(t, "the invalid edit to be reported", func() bool {
		return strings.Contains(out.String(), "workflow_front_matter_not_a_map")
	})
	if !serving("armed")() {
		t.Fatalf("invalid edit replaced the workflow: %+v", loader.Current())
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	confEventually(t, "the removal to be reported", func() bool {
		return strings.Contains(out.String(), "missing_workflow_file")
	})
	if !serving("armed")() {
		t.Fatalf("removal replaced the workflow: %+v", loader.Current())
	}

	confReplace(t, path, "---\nagent: {max_concurrent_agents: 2}\n---\nrecreated")
	confEventually(t, "the recreated file", serving("recreated"))
	if got := loader.Current().MaxConcurrentAgents; got != 2 {
		t.Fatalf("max_concurrent_agents = %d, want the reloaded 2", got)
	}
}
