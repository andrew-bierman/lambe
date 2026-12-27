//go:build !unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// symphonyWorkspaceLock holds an exclusive cross-platform lock file inside the
// reserved Symphony workspace root (Windows cannot byte-range lock a directory).
type symphonyWorkspaceLock struct {
	fl *flock.Flock
}

func (lock *symphonyWorkspaceLock) Release() error {
	if lock == nil || lock.fl == nil {
		return nil
	}
	err := lock.fl.Unlock()
	lock.fl = nil
	return err
}

func reserveSymphonyWorkspace(root, owner string) (string, *symphonyWorkspaceLock, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || filepath.Dir(root) == root {
		return "", nil, errors.New("workspace root must be a dedicated absolute directory")
	}
	if info, err := os.Lstat(root); err == nil { // #nosec G703 -- operator-selected workspace root
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", nil, fmt.Errorf("reserve workspace root %s: workspace root must be a real directory", root)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, fmt.Errorf("prepare workspace root: %w", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil { // #nosec G703 -- operator-selected workspace root
		return "", nil, fmt.Errorf("prepare workspace root: %w", err)
	}
	dirRoot, err := os.OpenRoot(root)
	if err != nil {
		return "", nil, fmt.Errorf("reserve workspace root %s: %w", root, err)
	}
	defer func() { _ = dirRoot.Close() }()

	lockPath := filepath.Join(root, ".lambe-workspace.lock")
	if info, lerr := os.Lstat(lockPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 { // #nosec G703 -- derived from validated workspace root
		return "", nil, fmt.Errorf("reserve workspace root %s: lock file must not be a symlink", root)
	}
	fl := flock.New(lockPath, flock.SetFlag(os.O_CREATE|os.O_RDWR), flock.SetPermissions(0o600))
	locked, err := fl.TryLock()
	if err != nil {
		return "", nil, fmt.Errorf("reserve workspace root %s: %w", root, err)
	}
	if !locked {
		return "", nil, fmt.Errorf("reserve workspace root %s: %w: workspace root %s", root, daemon.ErrLockHeld, root)
	}
	if err := reserveWorkspaceOwnerRoot(dirRoot, owner); err != nil {
		_ = fl.Unlock()
		return "", nil, fmt.Errorf("reserve workspace root %s: %w", root, err)
	}
	return root, &symphonyWorkspaceLock{fl: fl}, nil
}

func reserveWorkspaceOwnerRoot(dirRoot *os.Root, owner string) error {
	const marker = ".lambe-workspace-owner"
	file, err := dirRoot.Open(marker)
	if errors.Is(err, os.ErrNotExist) {
		file, err = dirRoot.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, writeErr := io.WriteString(file, owner+"\n")
		return errors.Join(writeErr, file.Close())
	}
	if err != nil {
		return fmt.Errorf("open workspace owner marker: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 128 {
		return errors.New("workspace root has an invalid owner marker")
	}
	saved, err := io.ReadAll(io.LimitReader(file, 129))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(saved)) != owner {
		return errors.New("workspace root already belongs to another workflow")
	}
	return nil
}
