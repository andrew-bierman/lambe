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

// rexScript runs $2 with the remaining parameters, and stores the streams and
// exit status in the private directory $1 below the host user's home. A
// terminal wraps and restyles output, so files are the only faithful channel.
const rexScript = `umask 077
d="$HOME/$1"; s=$2; shift 2
mkdir -p "$d" || exit 1
sh -c "$s" lambe "$@" >"$d/out" 2>"$d/err" </dev/null
echo $? >"$d/rc"`

// Rex runs commands on a Rex server through the rex CLI. Each command gets a
// throwaway session on the host, removed when the command ends.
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
	dir := ".cache/lambe/remote/" + id
	args := []string{
		"new", "lambe-" + id, "--shell=none", "--keep-open", "--json", "--",
		"sh", "-c", rexScript, "lambe", dir, cmd.Script,
	}
	res, err := r.call(ctx, append(args, cmd.Args...)...)
	if err != nil {
		// The session may exist even though its creation was not observed.
		r.cleanup(ctx, "lambe-"+id, dir)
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
		r.cleanup(ctx, "lambe-"+id, dir)
		return Result{}, fmt.Errorf("rex %s: unexpected response to session creation", r.target)
	}
	defer r.cleanup(ctx, created.SessionID, dir)
	// The stored status is authoritative: rex reuses small exit statuses for
	// its own failures, so the wait's status alone would be ambiguous.
	if _, err := r.call(ctx, "wait", created.Windows[0].BlockIDs[0], "-s", created.SessionID); err != nil {
		return Result{}, err
	}
	return r.fetch(ctx, dir)
}

// fetch copies the stored result back and decodes it.
func (r *Rex) fetch(ctx context.Context, dir string) (Result, error) {
	local, err := os.MkdirTemp("", "lambe-rex-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(local) }()
	dest := filepath.Join(local, "result")
	res, err := r.call(ctx, "cp", "-r", ":"+dir, dest)
	if err != nil {
		return Result{}, err
	}
	if res.ExitCode != 0 {
		return Result{}, fmt.Errorf("rex %s: %w: fetch result: %s", r.target, ErrUnreachable, detail(res))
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

// cleanup ends the session, then removes the output directory with a second
// self-ending one. Failures leave only private scratch files behind.
func (r *Rex) cleanup(ctx context.Context, session, dir string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rexCleanupBound)
	defer cancel()
	_, _ = r.call(ctx, "kill", session)
	_, _ = r.call(ctx, "new", "--shell=none", "--json", "--", "sh", "-c", `rm -rf -- "$HOME/$1"`, "lambe", dir)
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
