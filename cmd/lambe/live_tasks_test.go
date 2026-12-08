package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestTaskActionsRefusePinnedOrCollidingCheckpoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const id = "board/task-1"
	if err := requireUnpinnedTask(dir, id); err != nil {
		t.Fatal(err)
	}
	// A colliding or unreadable record is still evidence that this slot is pinned.
	path := filepath.Join(dir, symphony.SanitizeKey(id)+".json")
	if err := os.WriteFile(path, []byte("unrecognized checkpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireUnpinnedTask(dir, id); err == nil || !strings.Contains(err.Error(), "pinned continuation") {
		t.Fatalf("pinned task = %v, want refusal", err)
	}
}
