package daemon

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Gate output is arbitrary program output and is printed to the operator's
// terminal, so its summary must be valid text without terminal controls.
func TestSummarizeGateOutputIsSafeToPrint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"plain first line", "FAIL one\nFAIL two", "FAIL one"},
		{"color codes", "\x1b[31mFAIL\x1b[0m one\nmore", "FAIL one"},
		{"window title", "\x1b]0;owned\x07FAIL", "FAIL"},
		{"cut between characters", strings.Repeat("a", 71) + "é tail", strings.Repeat("a", 71) + "…"},
		{"exactly at the cap", strings.Repeat("a", 72), strings.Repeat("a", 72)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := summarizeGateOutput(tc.in)
			if got != tc.want || !utf8.ValidString(got) {
				t.Errorf("summarizeGateOutput(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
