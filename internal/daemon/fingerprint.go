package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/andrew-bierman/lambe/internal/config"
)

// maxManifestBytes bounds one Dolt manifest read; real ones are a few hundred
// bytes.
const maxManifestBytes = 1 << 20

// storeFingerprint returns a value that changes whenever a store is written,
// without starting bd or an adapter.
//
// For an embedded Beads store it hashes each database's Dolt manifest, which
// names the current root. Modification times cannot serve there: every bd read
// rewrites those files with the same content, so a watcher on them would wake
// on its own scans. For a command store it hashes the state of the files the
// operator listed under watch; see watchFingerprint.
//
// ok is false when the store has no such signal (a command adapter without
// watch, a Dolt server, a redirect, or JSONL storage) and must be polled.
func storeFingerprint(t config.Tracker) (sum [sha256.Size]byte, ok bool) {
	if t.Type == "command" {
		return watchFingerprint(t.WatchPaths())
	}
	manifests, ok := doltManifests(t)
	if !ok {
		return sum, false
	}
	return manifestSum(manifests), true
}

// doltManifest is one embedded database's manifest as read at one moment.
type doltManifest struct {
	path string
	data []byte
}

func manifestSum(manifests []doltManifest) [sha256.Size]byte {
	h := sha256.New()
	for _, m := range manifests {
		_, _ = h.Write([]byte(m.path + "\x00"))
		_, _ = h.Write(m.data)
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// doltManifests reads the manifest of every database in an embedded Beads
// store. ok is false for any other store.
func doltManifests(t config.Tracker) (manifests []doltManifest, ok bool) {
	beads := filepath.Join(t.Path, ".beads")
	meta, err := readBounded(filepath.Join(beads, "metadata.json"))
	if err != nil {
		return nil, false
	}
	var mode struct {
		DoltMode string `json:"dolt_mode"`
	}
	if json.Unmarshal(meta, &mode) != nil || mode.DoltMode != "embedded" {
		return nil, false
	}
	if _, err := os.Lstat(filepath.Join(beads, "redirect")); err == nil {
		return nil, false
	}
	// List the directory instead of globbing: the store's path may itself
	// contain glob metacharacters.
	databases, err := os.ReadDir(filepath.Join(beads, "embeddeddolt"))
	if err != nil {
		return nil, false
	}
	for _, db := range databases { // ReadDir sorts its results
		path := filepath.Join(beads, "embeddeddolt", db.Name(), ".dolt", "noms", "manifest")
		if _, err := os.Lstat(path); err != nil {
			continue // not a database
		}
		data, err := readBounded(path)
		if err != nil {
			return nil, false
		}
		manifests = append(manifests, doltManifest{path: path, data: data})
	}
	return manifests, len(manifests) > 0
}

// watchFingerprint hashes the path, size, modification time and mode of each
// file, in order. It opens nothing, so a large database costs one stat. A
// symbolic link stands for its target. A missing file is a state of its own, so
// creating or deleting one is a change.
//
// ok is false when there is nothing to watch, or when a file's state cannot be
// read: a store must not look quiet because its signal is out of reach.
func watchFingerprint(paths []string) (sum [sha256.Size]byte, ok bool) {
	if len(paths) == 0 {
		return sum, false
	}
	h := sha256.New()
	for _, path := range paths {
		info, err := os.Stat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			_, _ = fmt.Fprintf(h, "%s\x00absent\x00", path)
		case err != nil:
			return sum, false
		default:
			_, _ = fmt.Fprintf(h, "%s\x00%d %d %d\x00", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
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
