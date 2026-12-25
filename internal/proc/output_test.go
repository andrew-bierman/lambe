// SPDX-License-Identifier: GPL-3.0-or-later

package proc_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// TestRunCommandTailBoundsAFlood pins that a flood costs a bounded amount of
// memory and that its end, where a failure is explained, survives.
func TestRunCommandTailBoundsAFlood(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, err := proc.RunCommandTail(t.Context(), t.TempDir(), "sh", "-c", "yes é | head -n 20000000; echo the reason; exit 3")
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Error("exit status lost")
	}
	// The bound falls inside an é, which must not be cut in half.
	if len(out) > 1<<20+100 || !strings.HasPrefix(out, "[truncated] ") || !strings.HasSuffix(out, "é\nthe reason\n") || !utf8.ValidString(out) {
		t.Errorf("kept %d bytes: %.20q...%q", len(out), out, out[max(0, len(out)-20):])
	}
	if spent := after.TotalAlloc - before.TotalAlloc; spent > 32<<20 {
		t.Errorf("capturing the flood allocated %d MiB", spent>>20)
	}
}

func TestRunCommandTailKeepsShortOutputWhole(t *testing.T) {
	if out, err := proc.RunCommandTail(t.Context(), t.TempDir(), "sh", "-c", "echo out; echo err >&2"); err != nil || out != "out\nerr\n" {
		t.Fatalf("output = %q, %v", out, err)
	}
}

// TestRunCommandReturnsALargeReplyWhole pins that callers which parse output
// get all of it, however large.
func TestRunCommandReturnsALargeReplyWhole(t *testing.T) {
	issues := make([]string, 8000)
	for i := range issues {
		issues[i] = strings.Repeat("description ", 100)
	}
	reply, err := json.Marshal(issues)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(file, reply, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := proc.RunCommand(t.Context(), t.TempDir(), "cat", file)
	if err != nil || out != string(reply) {
		t.Fatalf("got %d of %d bytes, %v", len(out), len(reply), err)
	}
}
