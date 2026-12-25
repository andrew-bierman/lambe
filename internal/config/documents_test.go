package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadText(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(Options{File: path, Env: []string{}})
}

// The YAML parser stops at the second "---", so settings after it used to be
// dropped without a word.
func TestLoadRejectsASecondDocument(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"settings after a separator", "harness: claude\n---\nsupervisor:\n  tick_seconds: 99\n", "more than one YAML document"},
		{"malformed second document", "harness: claude\n---\nsupervisor: [\n", "yaml"},
		{"leading separator", "---\nharness: claude\n", ""},
		{"trailing separator", "harness: claude\n---\n", ""},
		{"empty file", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadText(t, tc.text)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("rejected: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The daemon multiplies tick_seconds by a second; an overflow made it panic in
// time.NewTicker after startup.
func TestLoadRejectsAnOverflowingTick(t *testing.T) {
	if _, err := loadText(t, "supervisor:\n  tick_seconds: 9223372037\n"); err == nil || !strings.Contains(err.Error(), "supervisor.tick_seconds") {
		t.Fatalf("err = %v, want tick_seconds rejected", err)
	}
	if _, err := loadText(t, "supervisor:\n  tick_seconds: 86400\n"); err != nil {
		t.Fatal(err)
	}
}
