//go:build unix

package tui

import (
	"io"
	"os"
	"testing"
	"time"
)

// TestSilentTerminalDoesNotBlock stands a pipe in for a terminal that never
// answers OSC 11: the query must give up near the budget, not after 5 s.
func TestSilentTerminalDoesNotBlock(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	start := time.Now()
	if _, ok := queryOSC11(io.Discard, int(r.Fd()), oscBudget); ok {
		t.Fatal("a silent terminal produced a colour")
	}
	// Generous slack for a loaded machine; the old behaviour was 5 s.
	if elapsed := time.Since(start); elapsed < oscBudget/2 || elapsed > 2*time.Second {
		t.Fatalf("query took %v, want about %v", elapsed, oscBudget)
	}
}

func TestAnsweringTerminal(t *testing.T) {
	for reply, wantDark := range map[string]bool{
		"\x1b]11;rgb:0000/0000/0000\a":     true,
		"\x1b]11;rgb:ffff/ffff/ffff\x1b\\": false,
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.WriteString(reply)
		dark, ok := queryOSC11(io.Discard, int(r.Fd()), time.Second)
		_ = r.Close()
		_ = w.Close()
		if !ok || dark != wantDark {
			t.Errorf("reply %q: dark=%v ok=%v, want dark=%v", reply, dark, ok, wantDark)
		}
	}
}
