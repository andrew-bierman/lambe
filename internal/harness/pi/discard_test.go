// SPDX-License-Identifier: GPL-3.0-or-later

package pi

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscardSessionKeepsTheConversationAside(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Driver{sessionFile: path}
	if err := d.DiscardSession(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("session still resumable: %v", err)
	}
	if _, err := os.Stat(path + ".discarded"); err != nil {
		t.Fatal(err)
	}
}
