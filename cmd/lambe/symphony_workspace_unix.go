//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// Lock the directory itself so reserving a workspace never opens predictable
// lock or PID files from a directory the operator may have reused.
type symphonyWorkspaceLock struct {
	dir *os.File
}

func (lock *symphonyWorkspaceLock) Release() error {
	if lock.dir == nil {
		return nil
	}
	err := lock.dir.Close()
	lock.dir = nil
	return err
}

func reserveSymphonyWorkspace(root, owner string) (string, *symphonyWorkspaceLock, error) {
	root, err := prepareSymphonyWorkspace(root)
	if err != nil {
		return "", nil, fmt.Errorf("prepare workspace root: %w", err)
	}
	dir, err := os.Open(root) // #nosec G304 -- canonical operator-selected workspace directory
	if err != nil {
		return "", nil, err
	}
	info, err := dir.Stat()
	if err == nil {
		err = validateSymphonyWorkspaceRoot(info)
	}
	if err == nil {
		err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = fmt.Errorf("%w: workspace root %s", daemon.ErrLockHeld, root)
		}
	}
	if err == nil {
		err = reserveWorkspaceOwner(dir, owner)
	}
	if err != nil {
		_ = dir.Close()
		return "", nil, fmt.Errorf("reserve workspace root %s: %w", root, err)
	}
	return root, &symphonyWorkspaceLock{dir: dir}, nil
}

func prepareSymphonyWorkspace(root string) (string, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || root == string(filepath.Separator) {
		return "", errors.New("workspace root must be a dedicated absolute directory")
	}
	// Walk top-down so every mkdir happens under an already trusted directory.
	// On shared sticky directories another user can race to create a missing
	// name, but checking ownership before taking the next step prevents that
	// entry from redirecting workspace creation.
	parent := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(root, parent), parent)
	for i, part := range parts {
		path := filepath.Join(parent, part)
		info, err := os.Lstat(path) // #nosec G703 -- inspect one component of the operator-selected workspace without following it
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) { // #nosec G703 -- one path component under a validated parent
				return "", err
			}
			info, err = os.Lstat(path) // #nosec G703 -- verify the new entry, including if mkdir raced
		}
		if err != nil {
			return "", err
		}
		if i == len(parts)-1 {
			if err := validateSymphonyWorkspaceRoot(info); err != nil {
				return "", fmt.Errorf("%s: %w", path, err)
			}
			return path, nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// Allow standard system aliases, e.g. macOS /var -> /private/var.
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || (stat.Uid != 0 && int(stat.Uid) != os.Geteuid()) {
				return "", fmt.Errorf("workspace ancestor %s is an untrusted symbolic link", path)
			}
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				return "", err
			}
			if err := validateSymphonyWorkspaceParents(path); err != nil {
				return "", err
			}
		} else if err := validateSymphonyWorkspaceParent(path, info); err != nil {
			return "", err
		}
		parent = path
	}
	return "", errors.New("workspace root is empty")
}

func validateSymphonyWorkspaceParents(parent string) error {
	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir) // #nosec G703 -- check ownership of canonical workspace ancestors
		if err != nil {
			return err
		}
		if err := validateSymphonyWorkspaceParent(dir, info); err != nil {
			return err
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

func validateSymphonyWorkspaceParent(path string, info os.FileInfo) error {
	// Sticky shared ancestors such as /tmp are safe when their owner is
	// trusted and their children also pass these ownership checks.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || (stat.Uid != 0 && int(stat.Uid) != os.Geteuid()) ||
		(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
		return fmt.Errorf("workspace ancestor %s is not owned and protected by this user or root", path)
	}
	return nil
}

func validateSymphonyWorkspaceRoot(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
		return errors.New("workspace root must be owned by this user and writable only by its owner")
	}
	return nil
}

func reserveWorkspaceOwner(dir *os.File, owner string) error {
	const marker = ".lambe-workspace-owner"
	const flags = unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Openat(int(dir.Fd()), marker, unix.O_RDONLY|flags, 0)
	if errors.Is(err, os.ErrNotExist) {
		fd, err = unix.Openat(int(dir.Fd()), marker, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|flags, 0o600)
		if err != nil {
			return err
		}
		file := os.NewFile(uintptr(fd), marker)
		_, writeErr := io.WriteString(file, owner+"\n")
		return errors.Join(writeErr, file.Close())
	}
	if err != nil {
		return fmt.Errorf("open workspace owner marker: %w", err)
	}
	file := os.NewFile(uintptr(fd), marker)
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
