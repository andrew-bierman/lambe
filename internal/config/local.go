package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// LocalPath returns the untracked local override that sits beside a tracked
// file: the ".local" infix goes before the extension, so config.yaml maps to
// config.local.yaml and WORKFLOW.md to WORKFLOW.local.md. A name without an
// extension gets a ".local" suffix.
func LocalPath(path string) string {
	ext := filepath.Ext(path)
	if ext == filepath.Base(path) { // a dotfile such as ".env"
		ext = ""
	}
	return strings.TrimSuffix(path, ext) + ".local" + ext
}

// CheckLocalFile refuses a local override file unless it is a regular file
// (not a symlink) that you own and nobody else can write. Local files can set
// commands, so a file someone else controls must not be picked up silently.
func CheckLocalFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("local override %s is not a regular file", path)
	}
	if !ownedAndPrivate(path, fi) {
		return fmt.Errorf("local override %s is not owned by you or is group/world-writable; fix its permissions", path)
	}
	return nil
}

// findLocal returns the local config file beside base, or "" when there is
// none. Only a regular base file has a sibling: a pipe such as /dev/fd/3 does
// not.
func findLocal(base string) (string, error) {
	if fi, err := os.Stat(base); err != nil || !fi.Mode().IsRegular() {
		return "", nil //nolint:nilerr // the base file's own read reports its errors
	}
	local := LocalPath(base)
	if _, err := os.Lstat(local); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("local config file: %w", err)
	}
	if err := CheckLocalFile(local); err != nil {
		return "", err
	}
	return local, nil
}

// readLayer reads and checks one YAML config layer: its size, dotted keys,
// unknown keys, and entries that set nothing.
func readLayer(path string) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	if info.Size() > MaxConfigBytes {
		return nil, fmt.Errorf("config file %s is larger than %d bytes", path, MaxConfigBytes)
	}
	// Read the file once: a second read of a pipe (--config <(...)) or
	// /dev/stdin is empty.
	data, err := file.Provider(path).ReadBytes()
	if err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	if len(data) > MaxConfigBytes {
		return nil, fmt.Errorf("config file %s is larger than %d bytes", path, MaxConfigBytes)
	}
	values, err := oneDocument{yaml.Parser()}.Unmarshal(data)
	if err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	if errs := checkDottedKeys(path, values); len(errs) > 0 {
		return nil, &errorCollection{errs: errs}
	}
	dropUnset(values)
	only := koanf.New(".")
	if err := only.Load(confmap.Provider(values, ""), nil); err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	if errs := checkFileKeys(path, only); len(errs) > 0 {
		return nil, &errorCollection{errs: errs}
	}
	return values, nil
}
