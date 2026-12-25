// SPDX-License-Identifier: GPL-3.0-or-later

package gate_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
)

// TestShellGateFloodStaysBounded pins that a gate which prints without limit
// keeps only the end of its output, and its exit code.
func TestShellGateFloodStaysBounded(t *testing.T) {
	_, err := gate.OsExec(t.Context(), t.TempDir(), "sh", "-c", "head -c 16000000 /dev/zero; echo the reason; exit 3")
	var exit *gate.ExitFailure
	if !errors.As(err, &exit) || exit.Code != 3 || !strings.HasSuffix(exit.Output, "the reason\n") {
		t.Fatalf("gate failure lost: %.100v", err)
	}
	if len(exit.Output) > 2<<20 {
		t.Fatalf("kept %d bytes of output", len(exit.Output))
	}
}

// TestLargeGhReplyIsParsedWhole pins that the bound on shell gates does not
// reach gh replies, which are parsed.
func TestLargeGhReplyIsParsedWhole(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")
	script := "#!/bin/sh\nprintf '{\"state\":\"MERGED\",\"body\":\"'\nhead -c 4000000 /dev/zero | tr '\\0' x\nprintf '\"}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a test executable
		t.Fatal(err)
	}
	gh := &gate.GhCLI{Bin: bin}
	if res, err := gh.CheckPR(t.Context(), "1"); err != nil || res != gate.GHPass {
		t.Fatalf("CheckPR = %v, %.200v", res, err)
	}
}
