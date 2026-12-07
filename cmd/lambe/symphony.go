package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
	"golang.org/x/sys/unix"
)

func runSymphony(cfg *config.Config, configPath string) error {
	if len(cfg.Workflows) != 0 {
		return usageError{fmt.Errorf("the Symphony profile takes one WORKFLOW.md")}
	}
	loader, err := symphony.NewLoader(cfg.WorkflowPath, symphony.OSEnv, nil)
	if err != nil {
		return fmt.Errorf("load Symphony workflow: %w", err)
	}
	wf := loader.Current()
	reader, workspace, err := symphonySettings(wf, filepath.Dir(cfg.WorkflowPath))
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("bash"); err != nil {
		return fmt.Errorf("locate bash to start Codex: %w", err)
	}
	workflow, err := filepath.EvalSymlinks(cfg.WorkflowPath)
	if err != nil {
		return fmt.Errorf("resolve Symphony workflow identity: %w", err)
	}
	provider, err := json.Marshal(wf.TrackerProvider)
	if err != nil {
		return fmt.Errorf("encode Symphony tracker identity: %w", err)
	}
	owner := fmt.Sprintf("%x", sha256.Sum256(append([]byte(workflow+"\x00"), provider...)))
	if wf.WorkspaceRoot == "" {
		workspace = filepath.Join(workspace, owner[:16])
	}
	workspace, lock, err := reserveSymphonyWorkspace(workspace, owner)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	cfg.WorkspaceRoot = workspace
	cfg.Trackers = []config.Tracker{{Name: "symphony", Type: "symphony", Path: workflow}}
	opts := daemonOptions(cfg, configPath)
	opts.SymphonyProfile = true
	opts.SymphonyInitialWorkflow = wf
	opts.Wire = daemon.WireSymphony(cfg, reader, opts.Actor)
	d, err := daemon.New(opts)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return d.Run(ctx)
}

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

func symphonySettings(wf *symphony.Workflow, dir string) (tracker.SymphonyReader, string, error) {
	if wf.TrackerKind != "command" {
		return nil, "", fmt.Errorf("tracker.kind must be command in Symphony mode")
	}
	if len(wf.TrackerActiveStates) == 0 || len(wf.TrackerTerminalStates) == 0 {
		return nil, "", fmt.Errorf("the Symphony command tracker needs active_states and terminal_states")
	}
	for _, name := range wf.TrackerSecretEnv {
		if name == mcp.DepthEnvVar {
			return nil, "", fmt.Errorf("tracker environment variable %q is reserved by Lambe", name)
		}
		if value, present := os.LookupEnv(name); !present || strings.TrimSpace(value) == "" {
			return nil, "", fmt.Errorf("tracker credential environment variable %q is unset or blank", name)
		}
	}
	for _, active := range wf.TrackerActiveStates {
		for _, terminal := range wf.TrackerTerminalStates {
			if strings.EqualFold(string(active), string(terminal)) {
				return nil, "", fmt.Errorf("tracker state %q cannot be both active and terminal", active)
			}
		}
	}
	items, ok := wf.TrackerProvider["command"].([]any)
	if !ok || len(items) == 0 {
		return nil, "", fmt.Errorf("tracker.provider.command must be a non-empty argument list")
	}
	argv := make([]string, len(items))
	for i, item := range items {
		arg, ok := item.(string)
		if !ok || strings.ContainsRune(arg, 0) {
			return nil, "", fmt.Errorf("tracker.provider.command[%d] must be a string without NUL", i)
		}
		argv[i] = arg
	}
	cwd := dir
	if raw, ok := wf.TrackerProvider["cwd"]; ok {
		path, ok := raw.(string)
		if !ok || strings.TrimSpace(path) == "" {
			return nil, "", fmt.Errorf("tracker.provider.cwd must be a non-empty path")
		}
		var err error
		cwd, err = resolveSymphonyPath(dir, path)
		if err != nil {
			return nil, "", err
		}
	}
	root := wf.WorkspaceRoot
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return nil, "", errors.New("could not locate a private workspace directory; set workspace.root")
		}
		root = filepath.Join(home, ".local", "state", "lambe", "symphony_workspaces")
	}
	workspace, err := resolveSymphonyPath(dir, root)
	if err != nil {
		return nil, "", err
	}
	reader, err := tracker.NewSymphonyCommand(argv, cwd)
	return reader, workspace, err
}

func resolveSymphonyPath(dir, path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/"))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}
