package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/andrew-bierman/lambe/internal/config"
)

// maxManifestBytes bounds one Dolt manifest read; real ones are a few hundred
// bytes.
const maxManifestBytes = 1 << 20

// storeFingerprint returns a value that changes whenever an embedded Beads
// store is written, without starting bd. It hashes each database's Dolt
// manifest, which names the current root. Modification times cannot serve:
// every bd read rewrites those files with the same content, so a watcher on
// them would wake on its own scans.
//
// ok is false when the store has no such signal (a command adapter, a Dolt
// server, a redirect, or JSONL storage) and must be polled.
func storeFingerprint(t config.Tracker) (sum [sha256.Size]byte, ok bool) {
	if t.Type == "command" {
		return sum, false
	}
	beads := filepath.Join(t.Path, ".beads")
	meta, err := readBounded(filepath.Join(beads, "metadata.json"))
	if err != nil {
		return sum, false
	}
	var mode struct {
		DoltMode string `json:"dolt_mode"`
	}
	if json.Unmarshal(meta, &mode) != nil || mode.DoltMode != "embedded" {
		return sum, false
	}
	if _, err := os.Lstat(filepath.Join(beads, "redirect")); err == nil {
		return sum, false
	}
	manifests, err := filepath.Glob(filepath.Join(beads, "embeddeddolt", "*", ".dolt", "noms", "manifest"))
	if err != nil || len(manifests) == 0 {
		return sum, false
	}
	h := sha256.New()
	for _, path := range manifests { // Glob sorts its results
		data, err := readBounded(path)
		if err != nil {
			return sum, false
		}
		_, _ = h.Write([]byte(path + "\x00"))
		_, _ = h.Write(data)
	}
	return [sha256.Size]byte(h.Sum(nil)), true
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- inside a configured tracker directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxManifestBytes))
}
