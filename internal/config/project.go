package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ProjectConfigRel is the project-level config file, relative to the project
// folder. It has the same schema as the user-level file.
var ProjectConfigRel = filepath.Join(".lambe", "config.yaml")

// FindProject returns the nearest <dir>/.lambe/config.yaml at or above start,
// never at or above home (a start outside home checks only start itself), or
// "" when there is none. The file must be a regular file (not a symlink) that
// you own and nobody else can write; anything else is an error, because
// silently falling back to another config would start the wrong daemon.
func FindProject(start, home string) (string, error) {
	// Resolve links so a symlinked home (macOS /var -> /private/var) compares equal.
	if r, err := filepath.EvalSymlinks(start); err == nil {
		start = r
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	start, home = filepath.Clean(start), filepath.Clean(home)
	sep := string(filepath.Separator)
	under := home != "" && home != "." && strings.HasPrefix(start+sep, home+sep)
	for dir := start; ; dir = filepath.Dir(dir) {
		if under && dir == home {
			return "", nil
		}
		p := filepath.Join(dir, ProjectConfigRel)
		if _, err := os.Lstat(p); err == nil {
			if err := CheckProjectFile(p); err != nil {
				return "", fmt.Errorf("%w, or pass --config to choose another file", err)
			}
			return p, nil
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", fmt.Errorf("check project config: %w; fix its permissions or pass --config", err)
		}
		if !under || filepath.Dir(dir) == dir {
			return "", nil
		}
	}
}

// CheckProjectFile refuses a file found inside a project folder unless it is a
// regular file (not a symlink) that you own and nobody else can write.
func CheckProjectFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("project config %s is not a regular file", path)
	}
	if !ownedAndPrivate(path, fi) {
		return fmt.Errorf("project config %s is not owned by you or is group/world-writable; fix its permissions", path)
	}
	return nil
}
