package symphony

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLoaderWatchFollowsSymlink edits the file behind a linked WORKFLOW.md,
// then points the link at another file and edits that one.
func TestLoaderWatchFollowsSymlink(t *testing.T) {
	t.Parallel()
	links := t.TempDir()
	first, second := filepath.Join(t.TempDir(), "a.md"), filepath.Join(t.TempDir(), "b.md")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(first, "first")
	write(second, "second")
	path := filepath.Join(links, "WORKFLOW.md")
	if err := os.Symlink(first, path); err != nil {
		t.Fatal(err)
	}
	loader, err := NewLoader(path, fixedEnv(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- loader.Watch(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	// edit repeats the write because the watch may not be armed yet.
	await := func(want string, edit func()) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); loader.Current().PromptBody != want; time.Sleep(150 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("prompt = %q, want %q", loader.Current().PromptBody, want)
			}
			edit()
		}
	}
	await("first, edited", func() { write(first, "first, edited") })
	next := filepath.Join(links, "next")
	if err := os.Symlink(second, next); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	await("second", func() {})
	await("second, edited", func() { write(second, "second, edited") })
}
