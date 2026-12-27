package symphony

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

const layeredBase = `---
harness: pi
model: base-model
env:
  A: "1"
  B: "2"
gates:
  dir: formulas
  checks:
    - {name: unit, type: shell, command: go test ./...}
    - {name: lint, type: shell, command: golangci-lint run}
hooks:
  before_run: make deps
agent:
  max_turns: 7
---
Do the {{ issue.title }} task.
`

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // umask may have narrowed it
		t.Fatal(err)
	}
}

func TestLocalWorkflowPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"WORKFLOW.md":            "WORKFLOW.local.md",
		"/repo/WORKFLOW.md":      "/repo/WORKFLOW.local.md",
		"/repo/review.flow.md":   "/repo/review.flow.local.md",
		"/repo/WORKFLOW":         "/repo/WORKFLOW.local",
		"/repo/.workflow":        "/repo/.workflow.local",
		"/repo/workflows/fix.md": "/repo/workflows/fix.local.md",
	} {
		if got := LocalWorkflowPath(in); got != want {
			t.Errorf("LocalWorkflowPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMergeLocalWorkflow(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, local string
		check       func(t *testing.T, wf *Workflow)
	}{
		"harness and model": {
			base:  layeredBase,
			local: "---\nharness: claude\nmodel: opus\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["harness"] != "claude" || wf.Extensions["model"] != "opus" {
					t.Errorf("extensions = %v, want claude/opus", wf.Extensions)
				}
			},
		},
		"maps merge key by key": {
			base:  layeredBase,
			local: "---\nenv:\n  B: local\n  C: \"3\"\nhooks:\n  after_run: echo done\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				want := map[string]any{"A": "1", "B": "local", "C": "3"}
				if got := wf.Extensions["env"]; !reflect.DeepEqual(got, want) {
					t.Errorf("env = %v, want %v", got, want)
				}
				if wf.Hooks[HookBeforeRun] != "make deps" || wf.Hooks[HookAfterRun] != "echo done" {
					t.Errorf("hooks = %v, want both base and local", wf.Hooks)
				}
			},
		},
		"lists replace whole": {
			base:  layeredBase,
			local: "---\ngates:\n  checks:\n    - {name: quick, type: shell, command: go vet ./...}\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				gates, _ := wf.Extensions["gates"].(map[string]any)
				if _, kept := gates["dir"]; kept {
					t.Errorf("gates.dir = %v, want the base gate source dropped for the local one", gates["dir"])
				}
				checks, _ := gates["checks"].([]any)
				if len(checks) != 1 || checks[0].(map[string]any)["name"] != "quick" {
					t.Errorf("gates.checks = %v, want only the local check", checks)
				}
			},
		},
		"null keeps the base value": {
			base:  layeredBase,
			local: "---\nharness:\nmodel: opus\nagent:\n  max_turns:\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["harness"] != "pi" || wf.Extensions["model"] != "opus" || wf.MaxTurns != 7 {
					t.Errorf("harness=%v model=%v max_turns=%d", wf.Extensions["harness"], wf.Extensions["model"], wf.MaxTurns)
				}
			},
		},
		"symphony settings override": {
			base:  layeredBase,
			local: "---\nagent:\n  max_turns: 2\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.MaxTurns != 2 {
					t.Errorf("max_turns = %d, want 2", wf.MaxTurns)
				}
			},
		},
		"base without front matter": {
			base:  "Just a prompt.\n",
			local: "---\nharness: agy\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["harness"] != "agy" || wf.PromptBody != "Just a prompt.\n" {
					t.Errorf("harness=%v body=%q", wf.Extensions["harness"], wf.PromptBody)
				}
			},
		},
		"base with comment-only front matter": {
			base:  "---\n# harness: pi\n---\nJust a prompt.\n",
			local: "---\nharness: agy\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["harness"] != "agy" || wf.PromptBody != "Just a prompt.\n" {
					t.Errorf("harness=%v body=%q", wf.Extensions["harness"], wf.PromptBody)
				}
			},
		},
		"another harness drops the base model": {
			base:  "---\nharness: claude\nmodel: opus\n---\n",
			local: "---\nharness: pi\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if model, set := wf.Extensions["model"]; wf.Extensions["harness"] != "pi" || set {
					t.Errorf("harness=%v model=%v, want pi without claude's model", wf.Extensions["harness"], model)
				}
			},
		},
		"the same harness keeps the base model": {
			base:  "---\nharness: claude\nmodel: opus\n---\n",
			local: "---\nharness: claude\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["model"] != "opus" {
					t.Errorf("model = %v, want opus", wf.Extensions["model"])
				}
			},
		},
		"a malformed harness reaches validation": {
			base:  "---\nharness: [a]\n---\n",
			local: "---\nharness: [b]\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if got := wf.Extensions["harness"]; !reflect.DeepEqual(got, []any{"b"}) {
					t.Errorf("harness = %v, want the local value for the settings check to refuse", got)
				}
			},
		},
		"dag replaces base stages": {
			base:  "---\nstages:\n  - {id: a, prompt: x}\n  - {id: b, prompt: x}\n---\n",
			local: "---\ndag:\n  stages:\n    - {id: c, prompt: x}\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if len(wf.Stages) != 1 || wf.Stages[0].ID != "c" {
					t.Errorf("stages = %+v, want only c", wf.Stages)
				}
			},
		},
		"stages replace base dag": {
			base:  "---\ndag:\n  - {id: a, prompt: x}\n---\n",
			local: "---\nstages:\n  - {id: c, prompt: x}\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if len(wf.Stages) != 1 || wf.Stages[0].ID != "c" {
					t.Errorf("stages = %+v, want only c", wf.Stages)
				}
			},
		},
		"local env references resolve": {
			base:  layeredBase,
			local: "---\nmodel: ${LOCAL_MODEL:-fallback}\n---\n",
			check: func(t *testing.T, wf *Workflow) {
				t.Helper()
				if wf.Extensions["model"] != "fallback" {
					t.Errorf("model = %v, want fallback", wf.Extensions["model"])
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			merged, err := MergeLocalWorkflow([]byte(tc.base), []byte(tc.local))
			if err != nil {
				t.Fatal(err)
			}
			wf, err := ParseWorkflow(merged, fixedEnv(nil))
			if err != nil {
				t.Fatalf("parse merged workflow: %v\n%s", err, merged)
			}
			if tc.base == layeredBase && wf.PromptBody != "Do the {{ issue.title }} task.\n" {
				t.Errorf("prompt body = %q, want the base body", wf.PromptBody)
			}
			tc.check(t, wf)
		})
	}
}

func TestMergeLocalWorkflowLeavesBaseAloneWhenLocalSetsNothing(t *testing.T) {
	t.Parallel()
	for name, local := range map[string]string{
		"empty file":         "",
		"empty front matter": "---\n---\n",
		"only nulls":         "---\nharness:\nmodel:\n---\n",
		"blank body":         "---\n---\n\n  \n",
		"comment only front": "---\n# harness: claude\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			merged, err := MergeLocalWorkflow([]byte(layeredBase), []byte(local))
			if err != nil {
				t.Fatal(err)
			}
			if string(merged) != layeredBase {
				t.Errorf("merged = %q, want the base unchanged", merged)
			}
		})
	}
}

func TestMergeLocalWorkflowRejects(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, local string
		class       error
		want        string
	}{
		"body without front matter": {base: layeredBase, local: "Use claude please.\n", class: ErrWorkflowParse, want: "must start with ---"},
		"prompt body":               {base: layeredBase, local: "---\nharness: claude\n---\nA different prompt.\n", class: ErrWorkflowParse, want: "prompt body"},
		"not a mapping":             {base: layeredBase, local: "---\n- a\n- b\n---\n", class: ErrFrontMatterNotMap, want: "local workflow"},
		"invalid yaml":              {base: layeredBase, local: "---\nharness: [\n---\n", class: ErrWorkflowParse, want: "local workflow"},
		"unterminated":              {base: layeredBase, local: "---\nharness: claude\n", class: ErrWorkflowParse, want: "unterminated"},
		"oversized":                 {base: layeredBase, local: "---\n#" + strings.Repeat("x", MaxWorkflowBytes) + "\n---\n", want: "larger than"},
		"broken base":               {base: "---\nharness: [\n---\n", local: "---\nharness: claude\n---\n", class: ErrWorkflowParse, want: "WORKFLOW.md"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := MergeLocalWorkflow([]byte(tc.base), []byte(tc.local))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if tc.class != nil && !errors.Is(err, tc.class) {
				t.Errorf("err = %v, want class %v", err, tc.class)
			}
		})
	}
}

func TestReadWorkflow(t *testing.T) {
	t.Parallel()
	t.Run("no local file returns the base bytes", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "WORKFLOW.md")
		writeFile(t, path, layeredBase, 0o600)
		got, err := ReadWorkflow(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != layeredBase {
			t.Errorf("content changed without a local file")
		}
	})
	t.Run("local file is merged", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "WORKFLOW.md")
		writeFile(t, path, layeredBase, 0o600)
		writeFile(t, filepath.Join(dir, "WORKFLOW.local.md"), "---\nharness: claude\n---\n", 0o600)
		got, err := ReadWorkflow(path)
		if err != nil {
			t.Fatal(err)
		}
		wf, err := ParseWorkflow(got, fixedEnv(nil))
		if err != nil {
			t.Fatal(err)
		}
		if wf.Extensions["harness"] != "claude" {
			t.Errorf("harness = %v, want claude", wf.Extensions["harness"])
		}
	})
	t.Run("missing base", func(t *testing.T) {
		t.Parallel()
		_, err := ReadWorkflow(filepath.Join(t.TempDir(), "WORKFLOW.md"))
		if !errors.Is(err, ErrMissingWorkflowFile) {
			t.Fatalf("err = %v, want ErrMissingWorkflowFile", err)
		}
	})
	t.Run("error names the local file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "WORKFLOW.md")
		writeFile(t, path, layeredBase, 0o600)
		writeFile(t, filepath.Join(dir, "WORKFLOW.local.md"), "---\nharness: [\n---\n", 0o600)
		_, err := ReadWorkflow(path)
		if err == nil || !strings.Contains(err.Error(), "WORKFLOW.local.md") {
			t.Fatalf("err = %v, want it to name WORKFLOW.local.md", err)
		}
	})
	t.Run("group-writable local file is refused", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "WORKFLOW.md")
		writeFile(t, path, layeredBase, 0o600)
		writeFile(t, filepath.Join(dir, "WORKFLOW.local.md"), "---\nharness: claude\n---\n", 0o620)
		_, err := ReadWorkflow(path)
		if err == nil || !strings.Contains(err.Error(), "group/world-writable") {
			t.Fatalf("err = %v, want a permissions error", err)
		}
	})
	t.Run("symlinked local file is refused", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "WORKFLOW.md")
		writeFile(t, path, layeredBase, 0o600)
		target := filepath.Join(dir, "elsewhere.md")
		writeFile(t, target, "---\nharness: claude\n---\n", 0o600)
		if err := os.Symlink(target, filepath.Join(dir, "WORKFLOW.local.md")); err != nil {
			t.Fatal(err)
		}
		_, err := ReadWorkflow(path)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want a not-regular-file error", err)
		}
	})
}

func TestLayeredLoaderAppliesLocalAndExactLoaderIgnoresIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "WORKFLOW.md")
	local := filepath.Join(dir, "WORKFLOW.local.md")
	writeFile(t, path, layeredBase, 0o600)
	writeFile(t, local, "---\nharness: claude\n---\n", 0o600)

	exact, err := NewLoader(path, fixedEnv(nil), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if got := exact.Current().Extensions["harness"]; got != "pi" {
		t.Errorf("exact loader harness = %v, want pi", got)
	}

	layered, err := NewLayeredLoader(path, fixedEnv(nil), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	withLocal := layered.Current()
	if got := withLocal.Extensions["harness"]; got != "claude" {
		t.Errorf("layered loader harness = %v, want claude", got)
	}
	if withLocal.Revision == exact.Current().Revision {
		t.Error("a local override must change the revision")
	}

	// Editing the local file reloads; a broken edit keeps the last good copy.
	writeFile(t, local, "---\nharness: agy\n---\n", 0o600)
	if err := layered.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := layered.Current().Extensions["harness"]; got != "agy" {
		t.Errorf("after edit harness = %v, want agy", got)
	}
	writeFile(t, local, "---\nharness: [\n---\n", 0o600)
	if err := layered.Reload(); err == nil {
		t.Fatal("a broken local file must fail the reload")
	}
	if got := layered.Current().Extensions["harness"]; got != "agy" {
		t.Errorf("after broken edit harness = %v, want the last good agy", got)
	}

	// Removing the local file restores the tracked workflow exactly.
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if err := layered.Reload(); err != nil {
		t.Fatal(err)
	}
	if layered.Current().Revision != exact.Current().Revision {
		t.Error("without a local file the revision must match the tracked file")
	}
}

func TestLayeredLoaderRejectsBadInitialLocal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "WORKFLOW.md")
	writeFile(t, path, layeredBase, 0o600)
	writeFile(t, filepath.Join(dir, "WORKFLOW.local.md"), "---\nagent:\n  max_turns: 0\n---\n", 0o600)
	if _, err := NewLayeredLoader(path, fixedEnv(nil), slog.Default()); err == nil || !strings.Contains(err.Error(), "max_turns") {
		t.Fatalf("err = %v, want the merged workflow's validation error", err)
	}
}

func TestLoaderWatchesLocalFileOnlyWhenLayered(t *testing.T) {
	t.Parallel()
	exact := &Loader{path: "/repo/WORKFLOW.md"}
	layered := &Loader{path: "/repo/WORKFLOW.md", layered: true}
	for _, tc := range []struct {
		name string
		op   fsnotify.Op
		want [2]bool
	}{
		{"/repo/WORKFLOW.md", fsnotify.Write, [2]bool{true, true}},
		{"/repo/WORKFLOW.md", fsnotify.Chmod, [2]bool{false, false}},
		{"/repo/WORKFLOW.local.md", fsnotify.Write, [2]bool{false, true}},
		{"/repo/WORKFLOW.local.md", fsnotify.Chmod, [2]bool{false, true}},
		{"/shared/target.md", fsnotify.Write, [2]bool{true, true}},
		{"/repo/other.md", fsnotify.Write, [2]bool{false, false}},
	} {
		ev := fsnotify.Event{Name: tc.name, Op: tc.op}
		if got := [2]bool{exact.watches(ev, "target.md"), layered.watches(ev, "target.md")}; got != tc.want {
			t.Errorf("watches(%v) exact/layered = %v, want %v", ev, got, tc.want)
		}
	}
}

func TestLayeredLoaderWatchAppliesLocalEdit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "WORKFLOW.md")
	writeFile(t, path, layeredBase, 0o600)
	loader, err := NewLayeredLoader(path, fixedEnv(nil), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = loader.Watch(ctx)
	}()

	time.Sleep(100 * time.Millisecond)
	deadline := time.After(5 * time.Second)
	for loader.Current().Extensions["harness"] != "claude" {
		edit := filepath.Join(dir, "local.next")
		writeFile(t, edit, "---\nharness: claude\n---\n", 0o600)
		if err := os.Rename(edit, filepath.Join(dir, "WORKFLOW.local.md")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-deadline:
			t.Fatal("watcher did not apply the local edit")
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

// reloadFailures is a log handler that signals each rejected reload.
type reloadFailures struct {
	slog.Handler
	seen chan struct{}
}

func (h reloadFailures) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, "workflow reload failed") {
		select {
		case h.seen <- struct{}{}:
		default:
		}
	}
	return nil
}

// The refusal tells the operator to fix the permissions, so doing that, which
// writes to no file, must be enough to apply the overlay.
func TestLayeredLoaderWatchAppliesPermissionFix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, local := filepath.Join(dir, "WORKFLOW.md"), filepath.Join(dir, "WORKFLOW.local.md")
	writeFile(t, path, layeredBase, 0o600)
	refused := make(chan struct{}, 1)
	loader, err := NewLayeredLoader(path, fixedEnv(nil), slog.New(reloadFailures{slog.Default().Handler(), refused}))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, local, "---\nharness: claude\n---\n", 0o666)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- loader.Watch(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	// The first reload follows the watch, so from here on only the chmod
	// event can cause another.
	select {
	case <-refused:
	case <-time.After(15 * time.Second):
		t.Fatal("the unsafe overlay was not refused")
	}
	if loader.Current().Extensions["harness"] != "pi" {
		t.Fatal("the unsafe overlay was applied")
	}
	if err := os.Chmod(local, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); loader.Current().Extensions["harness"] != "claude"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("watcher did not apply the overlay once its permissions were fixed")
		}
	}
}
