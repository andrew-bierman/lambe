package remote

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// rexCleanupBound bounds removal of the remote session and output files,
// which must run even when the command's own context has ended.
const rexCleanupBound = 10 * time.Second

// rexSessionTTL bounds the life of a session whose command has no deadline.
const rexSessionTTL = time.Hour

// rexFetchAttempts bounds each try at copying a result back, the last being
// limited only by the command's context. rex cp has been seen to stall for tens
// of seconds while the other calls answered at once, and a copy is atomic, so
// trying again is safe.
var rexFetchAttempts = []time.Duration{5 * time.Second, 10 * time.Second, 0}

// rexScript runs $4 with the remaining parameters, and stores the streams and
// exit status in the private directory $1 below the host user's home. A
// terminal wraps and restyles output, so files are the only faithful channel.
//
// A Rex server keeps a session after its command exits, so a client that is
// killed would leave it behind. The script therefore leaves a watcher that ends
// its own session, labeled $2, once the directory is gone or after $3 seconds.
const rexScript = `umask 077
d="$HOME/$1"; label=$2; ttl=$3; s=$4; shift 4
mkdir -p "$d" || exit 1
(
  trap '' HUP INT TERM
  n=0
  while [ -d "$d" ] && [ "$n" -lt "$ttl" ]; do sleep 1; n=$((n+1)); done
  sleep 3
  rm -rf -- "$d"
  "${REX_BIN_DIR:+$REX_BIN_DIR/}rex" --autostart=false kill "$label"
) >/dev/null 2>&1 </dev/null &
sh -c "$s" lambe "$@" >"$d/out" 2>"$d/err" </dev/null
echo $? >"$d/rc"`

// Rex runs commands on a Rex server through the rex CLI. Each command gets one
// throwaway session on the host, ended when the command ends.
type Rex struct {
	target  string
	connect time.Duration
	exec    Exec
}

var _ Transport = (*Rex)(nil)

// call runs one rex client command against the host.
func (r *Rex) call(ctx context.Context, args ...string) (Result, error) {
	argv := append([]string{"rex", "--autostart=false", "--timeout", r.connect.String(), "-S", r.target}, args...)
	res, err := r.exec(ctx, nil, argv...)
	if err != nil {
		return res, fmt.Errorf("rex %s: %w", r.target, err)
	}
	return res, nil
}

// Run implements Transport.
func (r *Rex) Run(ctx context.Context, cmd Command) (Result, error) {
	if cmd.Stdin != nil {
		return Result{}, errors.New("rex transport does not support standard input")
	}
	id := strings.ToLower(rand.Text())
	label, dir := "lambe-"+id, ".cache/lambe/remote/"+id
	ttl := rexSessionTTL
	if deadline, ok := ctx.Deadline(); ok {
		ttl = time.Until(deadline) + time.Minute
	}
	args := []string{
		"new", label, "--shell=none", "--keep-open", "--json", "--",
		"sh", "-c", rexScript, "lambe", dir, label, strconv.Itoa(int(ttl / time.Second)), cmd.Script,
	}
	res, err := r.call(ctx, append(args, cmd.Args...)...)
	if err != nil {
		// The session may exist even though its creation was not observed.
		r.cleanup(ctx, label, dir)
		return Result{}, err
	}
	if res.ExitCode != 0 {
		return Result{}, fmt.Errorf("rex %s: %w: %s", r.target, ErrUnreachable, detail(res))
	}
	var created struct {
		SessionID string `json:"session_id"`
		Windows   []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(res.Stdout, &created); err != nil || created.SessionID == "" ||
		len(created.Windows) == 0 || len(created.Windows[0].BlockIDs) == 0 {
		r.cleanup(ctx, label, dir)
		return Result{}, fmt.Errorf("rex %s: unexpected response to session creation", r.target)
	}
	defer r.cleanup(ctx, created.SessionID, dir)
	// The stored status is authoritative: rex reuses small exit statuses for
	// its own failures, so the wait's status alone would be ambiguous.
	if _, err := r.call(ctx, "wait", created.Windows[0].BlockIDs[0], "-s", created.SessionID); err != nil {
		return Result{}, err
	}
	return r.fetch(ctx, created.SessionID, dir)
}

// fetch copies the stored result back and decodes it.
func (r *Rex) fetch(ctx context.Context, session, dir string) (Result, error) {
	local, err := os.MkdirTemp("", "lambe-rex-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(local) }()
	dest, err := r.copyResult(ctx, session, dir, local)
	if err != nil {
		return Result{}, err
	}
	var out Result
	status, err := readBounded(filepath.Join(dest, "rc"))
	if err != nil {
		return Result{}, fmt.Errorf("rex %s: %w: command ended without a status", r.target, ErrUnreachable)
	}
	if out.ExitCode, err = strconv.Atoi(strings.TrimSpace(string(status))); err != nil {
		return Result{}, fmt.Errorf("rex %s: invalid command status: %w", r.target, err)
	}
	if out.Stdout, err = readBounded(filepath.Join(dest, "out")); err != nil {
		return Result{}, fmt.Errorf("rex %s: read output: %w", r.target, err)
	}
	if out.Stderr, err = readBounded(filepath.Join(dest, "err")); err != nil {
		return Result{}, fmt.Errorf("rex %s: read diagnostics: %w", r.target, err)
	}
	return out, nil
}

// copyResult copies the remote directory below local and returns its path. The
// copy's block is kept in the command's session, so that ending the session
// also removes what an interrupted copy leaves.
func (r *Rex) copyResult(ctx context.Context, session, dir, local string) (string, error) {
	var last error
	for i, bound := range rexFetchAttempts {
		attempt, cancel := ctx, context.CancelFunc(func() {})
		if bound > 0 {
			attempt, cancel = context.WithTimeout(ctx, bound)
		}
		dest := filepath.Join(local, "result-"+strconv.Itoa(i))
		res, err := r.call(attempt, "cp", "-s", session, "-r", ":"+dir, dest)
		cancel()
		switch {
		case err == nil && res.ExitCode == 0:
			return dest, nil
		case err == nil:
			return "", fmt.Errorf("rex %s: %w: fetch result: %s", r.target, ErrUnreachable, detail(res))
		case ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded):
			return "", err
		}
		last = err
	}
	return "", last
}

// cleanup removes the output directory from inside the command's own session,
// then ends that session. It never creates another session, which the server
// would keep. Whatever fails here is left to the watcher in rexScript.
func (r *Rex) cleanup(ctx context.Context, session, dir string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rexCleanupBound)
	defer cancel()
	remove, stop := context.WithTimeout(ctx, rexCleanupBound/2)
	defer stop()
	_, _ = r.call(remove, "run", "-s", session, "--shell=none", "--wait", "--",
		"sh", "-c", `rm -rf -- "$HOME/$1"`, "lambe", dir)
	if res, err := r.call(ctx, "kill", session); err != nil || res.ExitCode != 0 {
		_, _ = r.call(ctx, "kill", session)
	}
}

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- path is inside this call's private temporary directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, MaxOutputBytes+1))
	if err == nil && len(data) > MaxOutputBytes {
		return nil, ErrOutputTooLarge
	}
	return data, err
}
