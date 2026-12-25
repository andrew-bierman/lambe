// Package hostqueue reads the work queues of other hosts. It runs each host's
// own `lambe global --json` through a remote transport, so state API tokens
// and loopback ports never leave the machine they belong to.
//
// Everything a host returns is untrusted. This package checks its shape and
// bounds its size; callers must still strip control characters before they
// write any of its text to a terminal.
package hostqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/remote"
)

// DefaultTimeout bounds one host's query when Client.Timeout is zero.
const DefaultTimeout = 10 * time.Second

const (
	// maxConcurrent caps the client processes running at once.
	maxConcurrent = 16
	// abandonGrace is how long a query may overrun its deadline. The Rex
	// transport uses it to end its remote session, which can otherwise take
	// far longer than the query's own timeout.
	abandonGrace = 2 * time.Second
	// maxDetailRunes bounds remote text quoted in an error.
	maxDetailRunes = 300
)

// Queue is one supervisor instance's work, as `lambe global --json` prints it.
type Queue struct {
	// Host is the configured name of the host the queue was read from, and
	// empty for this machine.
	Host string `json:"host,omitempty"`
	// StateDir is the state directory the instance was found in.
	StateDir string `json:"state_dir"`
	// Instance is the daemon's instance name.
	Instance string `json:"instance"`
	// Machine is the machine name the daemon reports for itself.
	Machine string `json:"machine,omitempty"`
	// ConfigPath is the config file the daemon loaded. ProjectDir is the
	// project folder when that file is a project-level .lambe/config.yaml,
	// and empty for a user-level or unknown config (the queue is then not
	// tied to one folder; see docs/OPERATIONS.md).
	ConfigPath string `json:"config_path,omitempty"`
	// ProjectDir is described with ConfigPath.
	ProjectDir string `json:"project_dir,omitempty"`
	// Rows are the ready and blocked tasks; empty, not null, when none.
	Rows []httpstate.QueueRowDTO `json:"rows"`
	// Runs are the active runs.
	Runs []Run `json:"runs,omitempty"`
	// Error says why the queue, or the whole host, could not be read.
	Error string `json:"error,omitempty"`
	// ErrorKind classifies Error when a whole host is unavailable.
	ErrorKind ErrorKind `json:"error_kind,omitempty"`
}

// Run is one active run of a Queue.
type Run struct {
	// ID is the issue identifier.
	ID string `json:"id"`
	// Title is the issue title.
	Title string `json:"title,omitempty"`
	// Phase is the run's supervision phase.
	Phase string `json:"phase"`
	// Attempt counts the run's attempts.
	Attempt int `json:"attempt,omitempty"`
	// Workflow names the workflow that runs the issue.
	Workflow string `json:"workflow,omitempty"`
}

// ErrorKind says why a host's queues are unavailable.
type ErrorKind string

// The reasons a host can be unavailable.
const (
	// KindOffline means the host could not be reached.
	KindOffline ErrorKind = "offline"
	// KindTimeout means the host did not answer in time.
	KindTimeout ErrorKind = "timeout"
	// KindLambeMissing means the host has no runnable lambe.
	KindLambeMissing ErrorKind = "lambe_missing"
	// KindIncompatible means the host's lambe rejected the query or
	// returned output this version cannot read.
	KindIncompatible ErrorKind = "incompatible"
	// KindFailed covers every other failure.
	KindFailed ErrorKind = "failed"
)

// Dialer returns the transport for host. connect bounds connection setup.
type Dialer func(host config.Host, connect time.Duration) (remote.Transport, error)

// Dial is the Dialer for real hosts.
func Dial(host config.Host, connect time.Duration) (remote.Transport, error) {
	return remote.New(remote.Options{Kind: host.Transport, Target: host.Target, ConnectTimeout: connect})
}

// Client queries hosts. Its zero value is ready to use.
type Client struct {
	// Timeout bounds each host's query; zero means DefaultTimeout.
	Timeout time.Duration
	// Dial overrides how hosts are reached; nil means the package's Dial.
	Dial Dialer
}

// Query reads every host concurrently and returns their queues in the order
// of hosts. A host that cannot be read contributes one Queue with its Error
// set; it never delays the others or fails the call.
func (c Client) Query(ctx context.Context, hosts []config.Host) []Queue {
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.Dial == nil {
		c.Dial = Dial
	}
	results := make([][]Queue, len(hosts))
	var group errgroup.Group
	group.SetLimit(maxConcurrent)
	for i, host := range hosts {
		group.Go(func() error {
			queues, err := c.queryHost(ctx, host)
			if err != nil {
				queues = []Queue{{Rows: []httpstate.QueueRowDTO{}, Error: err.message, ErrorKind: err.kind}}
			}
			for j := range queues {
				queues[j].Host = host.Name
			}
			results[i] = queues
			return nil
		})
	}
	_ = group.Wait()
	var all []Queue
	for _, queues := range results {
		all = append(all, queues...)
	}
	return all
}

// hostError is why one host's queues are unavailable. It is not an error
// value because it always ends up as data in a Queue.
type hostError struct {
	kind    ErrorKind
	message string
}

func failure(kind ErrorKind, format string, args ...any) *hostError {
	return &hostError{kind: kind, message: fmt.Sprintf(format, args...)}
}

// loginScript re-runs $1 under a login shell, where the user's PATH is set.
// The query's own streams travel as descriptors 3 and 4, so nothing a profile
// prints, or leaves running in the background, can reach them.
const loginScript = `s=$1; shift
exec sh -lc "$s" lambe "$@" 3>&1 4>&2 >/dev/null 2>&1`

// queryScript runs its arguments after $1 from the home directory, expanding
// a leading "~/" in each. It first writes the marker $1 to both streams:
// anything before it came from the account's shell startup files, which run
// before loginScript can redirect them.
const queryScript = `m=$1; shift
cd "$HOME" || exit 1
for a do
  shift
  case $a in "~/"*) a=$HOME/${a#"~/"};; "~") a=$HOME;; esac
  set -- "$@" "$a"
done
exec >&3 2>&4 3>&- 4>&-
echo "$m"; echo "$m" >&2
exec "$@"`

// command builds the query for host. It never passes a host-selecting flag,
// so a queried host cannot query others in turn.
func command(host config.Host, marker string) remote.Command {
	args := []string{queryScript, marker, host.Lambe, "global", "--json"}
	for _, dir := range host.StateDirs {
		args = append(args, "--state-dir", dir)
	}
	return remote.Command{Script: loginScript, Args: args}
}

func (c Client) queryHost(ctx context.Context, host config.Host) ([]Queue, *hostError) {
	// Connecting gets half the time, so that an unreachable host is reported
	// as offline instead of running into the overall deadline.
	transport, err := c.Dial(host, c.Timeout/2)
	if err != nil {
		return nil, failure(KindFailed, "cannot query this host: %s", bounded(err.Error()))
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	marker := "lambe-query-" + rand.Text()
	type outcome struct {
		res remote.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := transport.Run(ctx, command(host, marker))
		done <- outcome{res, err}
	}()
	var out outcome
	select {
	case out = <-done:
	case <-ctx.Done():
		select {
		case out = <-done:
		case <-time.After(abandonGrace):
			out.err = ctx.Err()
		}
	}
	if out.err != nil {
		return nil, c.transportError(host, out.err)
	}
	stdout, started := afterMarker(out.res.Stdout, marker)
	stderr, _ := afterMarker(out.res.Stderr, marker)
	if out.res.ExitCode != 0 {
		return nil, exitError(host, out.res.ExitCode, started, stderr)
	}
	if !started {
		return nil, failure(KindFailed, "the host's login shell ended before lambe started; check its shell profile")
	}
	queues, err := decode(stdout)
	if err != nil {
		return nil, failure(KindIncompatible, "unreadable output from the host's lambe; compare lambe versions: %s", bounded(err.Error()))
	}
	return queues, nil
}

// transportError explains a query whose command has no known result.
func (c Client) transportError(host config.Host, err error) *hostError {
	reason := err.Error()
	if _, cause, ok := strings.Cut(reason, remote.ErrUnreachable.Error()+": "); ok {
		reason = cause
	}
	detail := bounded(reason)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return failure(KindTimeout, "no answer within %s; check the host or raise --timeout", c.Timeout)
	case errors.Is(err, remote.ErrOutputTooLarge):
		return failure(KindIncompatible, "the host's lambe returned more than %d MiB", remote.MaxOutputBytes>>20)
	case errors.Is(err, exec.ErrNotFound):
		return failure(KindFailed, "the %s client is not installed on this machine", host.Transport)
	case errors.Is(err, remote.ErrUnreachable) && host.Transport == remote.KindRex:
		return failure(KindOffline, "host unreachable; check `rex -S %s whoami`: %s", host.Target, detail)
	case errors.Is(err, remote.ErrUnreachable):
		return failure(KindOffline, "host unreachable; check `ssh -o BatchMode=yes %s true`: %s", host.Target, detail)
	default:
		return failure(KindFailed, "query failed: %s", detail)
	}
}

// exitError explains a query that ran and exited with a non-zero status.
func exitError(host config.Host, code int, started bool, stderr []byte) *hostError {
	detail := bounded(string(stderr))
	if detail == "" {
		detail = "no error text"
	}
	switch {
	case code == 126 || code == 127:
		return failure(KindLambeMissing, "cannot run %q on the host; install lambe there, or set this host's lambe key to its full path", host.Lambe)
	case !started:
		return failure(KindFailed, "the host's login shell failed before lambe started (exit %d); check its shell profile: %s", code, detail)
	case code == 2:
		return failure(KindIncompatible, "the host's lambe rejected the query; upgrade lambe there: %s", detail)
	default:
		return failure(KindFailed, "lambe global failed on the host (exit %d): %s", code, detail)
	}
}

// afterMarker returns what follows the marker line, or all of data and false
// when the marker is absent.
func afterMarker(data []byte, marker string) ([]byte, bool) {
	if _, rest, ok := bytes.Cut(data, []byte(marker+"\n")); ok {
		return rest, true
	}
	return data, false
}

// decode reads the first JSON value of data as a list of queues. Fields it
// does not know are ignored, so a newer lambe stays readable.
func decode(data []byte) ([]Queue, error) {
	var queues []Queue
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&queues); err != nil {
		return nil, err
	}
	if queues == nil {
		return nil, errors.New("expected a list of queues, got null")
	}
	for i := range queues {
		q := &queues[i]
		if q.StateDir == "" {
			return nil, fmt.Errorf("queue %d has no state_dir", i)
		}
		if q.Rows == nil {
			q.Rows = []httpstate.QueueRowDTO{}
		}
		q.ErrorKind = ""
	}
	return queues, nil
}

// bounded condenses text to one line of limited length.
func bounded(text string) string {
	// Cut first: the input can be megabytes long.
	const maxBytes = 16 * maxDetailRunes
	if len(text) > maxBytes {
		text = text[:maxBytes]
	}
	runes := []rune(strings.Join(strings.Fields(strings.ToValidUTF8(text, "?")), " "))
	if len(runes) > maxDetailRunes {
		return string(runes[:maxDetailRunes]) + "…"
	}
	return string(runes)
}
