package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"time"
)

// AbandonGrace is how long a command may overrun its deadline. The Rex
// transport uses it to end its remote session, which can otherwise take far
// longer than the command's own timeout.
const AbandonGrace = 2 * time.Second

// loginScript re-runs $1 under a login shell, where the user's PATH is set.
// The command's own streams travel as descriptors 3 and 4, so nothing a
// profile prints, or leaves running in the background, can reach them.
const loginScript = `s=$1; shift
exec sh -lc "$s" lambe "$@" 3>&1 4>&2 >/dev/null 2>&1`

// homeScript runs its arguments after $1 from the home directory, expanding
// a leading "~/" in each. It first writes the marker $1 to both streams:
// anything before it came from the account's shell startup files, which run
// before loginScript can redirect them.
const homeScript = `m=$1; shift
cd "$HOME" || exit 1
for a do
  shift
  case $a in "~/"*) a=$HOME/${a#"~/"};; "~") a=$HOME;; esac
  set -- "$@" "$a"
done
exec >&3 2>&4 3>&- 4>&-
echo "$m"; echo "$m" >&2
exec "$@"`

// LoginResult is the outcome of a program run through a host's login shell.
type LoginResult struct {
	Result
	// Started reports that the shell reached the program: Stdout and Stderr
	// then hold only what the program wrote.
	Started bool
}

// RunLogin runs argv on the host from the home directory, with the PATH of
// the user's login shell. Arguments are passed as words, never as shell text;
// one beginning "~/" is expanded. It returns soon after ctx ends even when
// the transport does not. Started is set on a failed call too when the output
// so far shows the program ran.
func RunLogin(ctx context.Context, t Transport, argv []string) (LoginResult, error) {
	marker := "lambe-query-" + rand.Text()
	cmd := Command{Script: loginScript, Args: append([]string{homeScript, marker}, argv...)}
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := t.Run(ctx, cmd)
		done <- outcome{res, err}
	}()
	var out outcome
	select {
	case out = <-done:
	case <-ctx.Done():
		select {
		case out = <-done:
		case <-time.After(AbandonGrace):
			out.err = ctx.Err()
		}
	}
	var result LoginResult
	result.ExitCode = out.res.ExitCode
	result.Stdout, result.Started = afterMarker(out.res.Stdout, marker)
	result.Stderr, _ = afterMarker(out.res.Stderr, marker)
	return result, out.err
}

// afterMarker returns what follows the marker line, or all of data and false
// when the marker is absent.
func afterMarker(data []byte, marker string) ([]byte, bool) {
	if _, rest, ok := bytes.Cut(data, []byte(marker+"\n")); ok {
		return rest, true
	}
	return data, false
}
