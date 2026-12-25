package symphony

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// A hook runs in its own process group, so it survives a daemon that is
// killed. While one runs, a record next to its workspace holds, one per line,
// the marker in the hook's environment, the identity of the daemon process,
// and the hook's process group. The next daemon uses it to stop the hook
// before it touches the workspace.

// hookLauncher records its own pid, which is the hook's process group, and
// becomes the hook's shell. The marker travels by file because arguments are
// visible to every user. $0 is the record and $1 the hook command.
const hookLauncher = `{ read -r ` + proc.AgentRunEnv + ` <"$0" && echo $$ >>"$0"; } 2>/dev/null
export ` + proc.AgentRunEnv + `
exec sh -lc "$1"`

// hookRecordPath returns the record of the hook running in a workspace. No
// sanitized key contains a plus sign, and the hash bounds the name's length.
func hookRecordPath(dir string) (string, error) {
	dir, err := filepath.Abs(dir) // the launcher runs in another directory
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(filepath.Base(dir)))
	return filepath.Join(filepath.Dir(dir), ".hook+"+hex.EncodeToString(sum[:16])), nil
}

// recordHook writes the record that hookLauncher completes, and returns its path.
func recordHook(dir string) (string, error) {
	path, err := hookRecordPath(dir)
	if err != nil {
		return "", err
	}
	self, err := proc.ProcessIdentity(os.Getpid())
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, []byte(rand.Text()+"\n"+self+"\n"), 0o600)
}

// stopStaleHook stops the hook an earlier daemon left running in the
// workspace of key. A process group that cannot be proven to be that hook is
// logged and left alone, because its id may have been reused.
func (m *WorkspaceManager) stopStaleHook(ctx context.Context, key string) error {
	dir, err := m.dirFor(SanitizeKey(key))
	if err != nil {
		return err
	}
	path, err := hookRecordPath(dir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- derived from the configured workspace root
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read hook record: %w", err)
	}
	if fields := strings.Fields(string(data)); len(fields) == 3 {
		pgid, err := strconv.Atoi(fields[2])
		if err == nil && pgid > 1 && proc.GroupAlive(pgid) {
			err = proc.TerminateMarkedGroup(ctx, pgid, fields[1], fields[0], time.Second)
			switch {
			case err == nil:
				m.Log.Info("stopped a workspace hook left by an earlier daemon", "dir", dir, "pgid", pgid)
			case errors.Is(err, proc.ErrGroupUnverified):
				m.Log.Warn("a workspace hook of an earlier daemon may still be running", "dir", dir, "pgid", pgid, "error", err)
			default:
				return fmt.Errorf("stop workspace hook of an earlier daemon: %w", err)
			}
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove hook record: %w", err)
	}
	return nil
}
