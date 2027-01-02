package symphony

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

func isWorkspaceKeyByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

func isCleanWorkspaceKey(key string) bool {
	if key == "" || key == "." || key == ".." || key[0] == '-' || key[len(key)-1] == '-' {
		return false
	}
	for i := range len(key) {
		if !isWorkspaceKeyByte(key[i]) {
			return false
		}
	}
	return true
}

// SanitizeKey reduces an arbitrary issue identifier to a workspace-safe key
// over [A-Za-z0-9._-]: disallowed runes become '-' and runs collapse to one
// dash. When sanitization changed the identifier, a 64-bit hash suffix of
// the original key is appended so two different identifiers that sanitize
// identically never share a workspace.
func SanitizeKey(key string) string {
	if isCleanWorkspaceKey(key) {
		return key
	}
	var b strings.Builder
	b.Grow(len(key))
	lastDash := false
	changed := false
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		default:
			changed = true
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	sanitized := strings.Trim(b.String(), "-")
	if sanitized == "" || sanitized == "." || sanitized == ".." {
		sanitized = "issue"
		changed = true
	}
	if sanitized != key {
		changed = true
	}
	if !changed {
		return sanitized
	}
	sum := sha256.Sum256([]byte(key))
	return sanitized + "-" + hex.EncodeToString(sum[:8])
}

func symphonyWorkspaceKey(identifier, issueID string) string {
	var key string
	if isCleanWorkspaceKey(identifier) {
		key = identifier
	} else {
		key = strings.Trim(strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
				r == '.', r == '_', r == '-':
				return r
			default:
				return '_'
			}
		}, identifier), "-")
		if key == "" || key == "." || key == ".." {
			key = "issue"
		}
	}
	// Leave room for the hash suffixes under the usual 255-byte name limit.
	key = key[:min(len(key), 200)]
	if key != identifier {
		sum := sha256.Sum256([]byte(identifier))
		key += "_" + hex.EncodeToString(sum[:8])
	}
	// Bind the path to the opaque ID even if another task has the same label.
	issueHash := sha256.Sum256([]byte(issueID))
	return key + "_" + hex.EncodeToString(issueHash[:16])
}

// Workspace is one per-issue working directory under the manager's root.
type Workspace struct {
	// Key is the sanitized workspace key.
	Key string
	// Dir is the absolute workspace path, always under the root.
	Dir string
	// IsNew reports whether this Ensure created the directory.
	IsNew bool
}

// WorkspaceManager creates, removes, and sweeps per-issue workspaces under
// Root, running the four lifecycle hooks with the workspace as cwd.
type WorkspaceManager struct {
	Root        string
	HookTimeout time.Duration
	Log         *slog.Logger
}

// NewWorkspaceManager returns a manager rooted at root. A nil logger uses
// slog.Default.
func NewWorkspaceManager(root string, log *slog.Logger) *WorkspaceManager {
	if log == nil {
		log = slog.Default()
	}
	return &WorkspaceManager{Root: root, HookTimeout: DefaultHookTimeout, Log: log}
}

// dirFor returns the workspace directory for a sanitized key, refusing
// paths that escape the root.
func (m *WorkspaceManager) dirFor(key string) (string, error) {
	dir := filepath.Join(m.Root, key)
	rel, err := filepath.Rel(m.Root, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace path %s escapes root %s", dir, m.Root)
	}
	return dir, nil
}

// incompletePath returns the marker file that exists while the workspace of a
// sanitized key is only partly created or removed. No sanitized key contains
// a plus sign, and the hash keeps the name within the file system's limit.
func (m *WorkspaceManager) incompletePath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(m.Root, ".incomplete+"+hex.EncodeToString(sum[:16]))
}

func (m *WorkspaceManager) markIncomplete(key string) error {
	return os.WriteFile(m.incompletePath(key), []byte(key+"\n"), 0o600)
}

// discard deletes a workspace and then its incomplete marker, which stays
// behind when the deletion fails.
func (m *WorkspaceManager) discard(key, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Remove(m.incompletePath(key)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// isIncomplete reports whether an earlier creation or removal did not finish.
func (m *WorkspaceManager) isIncomplete(key string) (bool, error) {
	_, err := os.Lstat(m.incompletePath(key))
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// Ensure returns the workspace for key, creating it when absent. On a new
// directory the after_create hook runs with the workspace as cwd; its
// failure is fatal to creation: the directory is removed and the error
// returned, so creation can be retried on a later tick. Existing
// directories are reused across runs and never re-run after_create, except
// that one whose creation or removal was interrupted is created again.
func (m *WorkspaceManager) Ensure(ctx context.Context, key string, hooks map[HookName]string) (*Workspace, error) {
	key = SanitizeKey(key)
	dir, err := m.dirFor(key)
	if err != nil {
		return nil, err
	}
	info, statErr := os.Lstat(dir)
	existed := statErr == nil
	if existed && !info.IsDir() {
		return nil, fmt.Errorf("workspace %s is not a directory", dir)
	}
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("stat workspace: %w", statErr)
	}
	incomplete, err := m.isIncomplete(key)
	if err != nil {
		return nil, fmt.Errorf("stat workspace marker: %w", err)
	}
	if incomplete {
		m.Log.Warn("replacing incomplete workspace", "dir", dir)
		if err := m.discard(key, dir); err != nil {
			return nil, fmt.Errorf("remove incomplete workspace: %w", err)
		}
		existed = false
	}
	cmd := hooks[HookAfterCreate]
	if !existed && cmd != "" {
		if err := os.MkdirAll(m.Root, 0o750); err != nil {
			return nil, fmt.Errorf("create workspace root: %w", err)
		}
		if err := m.markIncomplete(key); err != nil {
			return nil, fmt.Errorf("mark workspace incomplete: %w", err)
		}
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}
	if existed {
		return &Workspace{Key: key, Dir: dir, IsNew: false}, nil
	}
	if cmd != "" {
		if hookErr := m.RunHook(ctx, HookAfterCreate, dir, cmd, m.hookTimeout()); hookErr != nil {
			m.Log.Error("after_create hook failed, removing workspace", "dir", dir, "error", hookErr)
			if rmErr := m.discard(key, dir); rmErr != nil {
				m.Log.Error("remove failed workspace", "dir", dir, "error", rmErr)
			}
			return nil, fmt.Errorf("after_create hook: %w", hookErr)
		}
		if err := os.Remove(m.incompletePath(key)); err != nil {
			return nil, fmt.Errorf("mark workspace complete: %w", err)
		}
	}
	return &Workspace{Key: key, Dir: dir, IsNew: true}, nil
}

// Remove runs before_remove (failures logged and ignored — cleanup
// proceeds) and then deletes the workspace directory. An incomplete workspace
// is deleted without the hook.
func (m *WorkspaceManager) Remove(ctx context.Context, key string, hooks map[HookName]string) error {
	key = SanitizeKey(key)
	dir, err := m.dirFor(key)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return m.discard(key, dir) // an interrupted removal may have left its marker
	}
	if err != nil {
		return fmt.Errorf("stat workspace: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace %s is not a directory", dir)
	}
	incomplete, err := m.isIncomplete(key)
	if err != nil {
		return fmt.Errorf("stat workspace marker: %w", err)
	}
	if cmd := hooks[HookBeforeRemove]; cmd != "" && !incomplete {
		if hookErr := m.RunHook(ctx, HookBeforeRemove, dir, cmd, m.hookTimeout()); hookErr != nil {
			m.Log.Warn("before_remove hook failed, removing anyway", "dir", dir, "error", hookErr)
		}
	}
	if err := m.markIncomplete(key); err != nil {
		// Deleting still helps, not least when the disk is full.
		m.Log.Warn("cannot mark workspace incomplete, removing anyway", "dir", dir, "error", err)
	}
	if err := m.discard(key, dir); err != nil {
		return fmt.Errorf("remove workspace: %w", err)
	}
	return nil
}

// RunBeforeRun runs the before_run hook in dir. A failure aborts the
// attempt.
func (m *WorkspaceManager) RunBeforeRun(ctx context.Context, dir string, hooks map[HookName]string) error {
	cmd := hooks[HookBeforeRun]
	if cmd == "" {
		return nil
	}
	return m.RunHook(ctx, HookBeforeRun, dir, cmd, m.hookTimeout())
}

// RunAfterRun runs the after_run hook in dir after every attempt,
// including timed-out or canceled ones. Failures are logged and ignored.
func (m *WorkspaceManager) RunAfterRun(ctx context.Context, dir string, hooks map[HookName]string) {
	cmd := hooks[HookAfterRun]
	if cmd == "" {
		return
	}
	if err := m.RunHook(ctx, HookAfterRun, dir, cmd, m.hookTimeout()); err != nil {
		m.Log.Warn("after_run hook failed, ignored", "dir", dir, "error", err)
	}
}

// RunHook executes one hook command with sh -lc, the workspace as cwd, and
// the configured timeout.
func (m *WorkspaceManager) RunHook(ctx context.Context, name HookName, dir, command string, timeout time.Duration) error {
	if command == "" {
		return nil
	}
	m.Log.Info("workspace hook started", "hook", name, "dir", dir)
	hookCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	argv := []string{"sh", "-lc", command}
	if record, err := recordHook(dir); err != nil {
		m.Log.Warn("cannot record workspace hook; a killed daemon would leave it running", "hook", name, "dir", dir, "error", err)
	} else {
		defer func() { _ = os.Remove(record) }()
		argv = []string{"sh", "-c", hookLauncher, record, command}
	}
	out, err := proc.RunCommandTail(hookCtx, dir, argv...)
	if ctx.Err() != nil {
		return fmt.Errorf("hook %s canceled: %w", name, ctx.Err())
	}
	if hookCtx.Err() != nil {
		return fmt.Errorf("hook %s timed out after %s", name, timeout)
	}
	if err != nil {
		return fmt.Errorf("hook %s: %w: %s", name, err, hookOutputTail(out))
	}
	return nil
}

// maxHookOutput bounds the hook output kept in an error, which is logged.
const maxHookOutput = 4096

// hookOutputTail returns the end of a hook's output, where the failure is.
func hookOutputTail(out string) string {
	out = strings.TrimSpace(out)
	if len(out) <= maxHookOutput {
		return out
	}
	return "[truncated] " + strings.ToValidUTF8(out[len(out)-maxHookOutput:], "")
}

// Sweep deletes every workspace directory under Root for which keep returns
// false. It is the startup sweep: workspaces are reused across runs and
// deleted only here or on terminal-state transitions.
func (m *WorkspaceManager) Sweep(keep func(dirName string) bool) error {
	entries, err := os.ReadDir(m.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("sweep workspaces: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if keep(e.Name()) {
			continue
		}
		m.Log.Info("startup sweep removing stale workspace", "dir", e.Name())
		if err := os.RemoveAll(filepath.Join(m.Root, e.Name())); err != nil {
			return fmt.Errorf("sweep remove %s: %w", e.Name(), err)
		}
	}
	return nil
}

func (m *WorkspaceManager) hookTimeout() time.Duration {
	if m.HookTimeout <= 0 {
		return DefaultHookTimeout
	}
	return m.HookTimeout
}
