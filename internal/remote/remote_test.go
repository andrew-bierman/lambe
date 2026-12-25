package remote

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// installClient puts a fake client program first on PATH, with a separate
// home directory standing in for the remote host's.
func installClient(t *testing.T, name, script string) (home string) {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o700); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_REMOTE_HOME", home)
	return home
}

// fakeSSH runs the command line the way sshd does: through the login shell.
const fakeSSH = `for last; do :; done
[ -n "$FAKE_SSH_DOWN" ] && { echo "ssh: connect to host: refused" >&2; exit 255; }
HOME=$FAKE_REMOTE_HOME exec sh -c "$last"`

// fakeRex implements the new, wait, cp, and kill subset Rex.Run uses.
const fakeRex = `while [ $# -gt 0 ]; do case $1 in
--autostart=false) shift;; --timeout|-S) shift 2;; *) break;; esac; done
[ -n "$FAKE_REX_DOWN" ] && { echo "Error: connecting to Rex server" >&2; exit 4; }
HOME=$FAKE_REMOTE_HOME; export HOME; cd "$HOME"
sub=$1; shift
case $sub in
new) while [ "$1" != -- ]; do shift; done; shift; "$@" >/dev/null 2>&1
  echo '{"session_id":"session:1","initial_windows":[{"block_ids":["block:1"]}]}';;
cp) cp -r "${2#:}" "$3";;
wait|kill) echo "$sub $*" >>"$HOME/calls";;
esac`

func TestTransportsRunCommands(t *testing.T) {
	clients := map[Kind]struct{ name, script string }{
		KindSSH: {"ssh", fakeSSH},
		KindRex: {"rex", fakeRex},
	}
	tests := []struct {
		name string
		cmd  Command
		want Result
	}{
		{"separate streams and status", Command{Script: `echo out; echo err >&2; exit 7`}, Result{Stdout: []byte("out\n"), Stderr: []byte("err\n"), ExitCode: 7}},
		{"arguments survive quoting", Command{Script: `printf '<%s>' "$@"`, Args: []string{"a b", `it's "$HOME"`, "", "-x\n;id"}}, Result{Stdout: []byte("<a b><it's \"$HOME\"><><-x\n;id>")}},
	}
	for kind, client := range clients {
		for _, tt := range tests {
			t.Run(string(kind)+"/"+tt.name, func(t *testing.T) {
				home := installClient(t, client.name, client.script)
				tr, err := New(Options{Kind: kind, Target: "box"})
				if err != nil {
					t.Fatal(err)
				}
				got, err := tr.Run(t.Context(), tt.cmd)
				if err != nil {
					t.Fatal(err)
				}
				if string(got.Stdout) != string(tt.want.Stdout) || string(got.Stderr) != string(tt.want.Stderr) || got.ExitCode != tt.want.ExitCode {
					t.Fatalf("got %q %q %d", got.Stdout, got.Stderr, got.ExitCode)
				}
				if left, _ := filepath.Glob(filepath.Join(home, ".cache/lambe/remote/*")); len(left) != 0 {
					t.Fatalf("remote scratch left behind: %v", left)
				}
			})
		}
	}
}

// TestArgumentsSurviveAFishLoginShell uses the real fish, which unlike POSIX
// shells treats a backslash inside single quotes as an escape.
func TestArgumentsSurviveAFishLoginShell(t *testing.T) {
	fish, err := exec.LookPath("fish")
	if err != nil || exec.Command(fish, "-c", "true").Run() != nil { //nolint:gosec // G204: a shell from PATH
		t.Skip("no fish")
	}
	installClient(t, "ssh", `for last; do :; done
HOME=$FAKE_REMOTE_HOME exec "$FAKE_LOGIN_SHELL" -c "$last"`)
	t.Setenv("FAKE_LOGIN_SHELL", fish)
	tr, _ := New(Options{Kind: KindSSH, Target: "box"})
	args := []string{`sed 's/\\/x/'`, `C:\\dir\`, `\'`, "", "a\nb"}
	got, err := tr.Run(t.Context(), Command{Script: `printf '<%s>' "$@"`, Args: args})
	if want := "<" + strings.Join(args, "><") + ">"; err != nil || string(got.Stdout) != want {
		t.Fatalf("got %q, %v; want %q (stderr %q)", got.Stdout, err, want, got.Stderr)
	}
}

func TestQuoteKeepsBackslashesOutOfSingleQuotes(t *testing.T) {
	if got, want := Quote(`a\b'c`), `'a'\\'b'\''c'`; got != want {
		t.Fatalf("Quote = %s, want %s", got, want)
	}
}

func TestUnreachableHostIsDistinctFromFailedCommand(t *testing.T) {
	installClient(t, "ssh", fakeSSH)
	t.Setenv("FAKE_SSH_DOWN", "1")
	ssh, _ := New(Options{Kind: KindSSH, Target: "box"})
	if _, err := ssh.Run(t.Context(), Command{Script: "true"}); !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("ssh error = %v", err)
	}
	installClient(t, "rex", fakeRex)
	t.Setenv("FAKE_REX_DOWN", "1")
	rex, _ := New(Options{Kind: KindRex, Target: "box"})
	if _, err := rex.Run(t.Context(), Command{Script: "true"}); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("rex error = %v", err)
	}
}

func TestSSHDeliversStdinAndHonorsDeadline(t *testing.T) {
	installClient(t, "ssh", fakeSSH)
	tr, _ := New(Options{Kind: KindSSH, Target: "box"})
	got, err := tr.Run(t.Context(), Command{Script: "cat", Stdin: []byte("secret")})
	if err != nil || string(got.Stdout) != "secret" {
		t.Fatalf("stdin: %q %v", got.Stdout, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := tr.Run(ctx, Command{Script: "sleep 30"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error = %v", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("canceled command was not killed")
	}
	if _, err := tr.Run(t.Context(), Command{Script: "head -c 9000000 /dev/zero"}); !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("overflow error = %v", err)
	}
}

func TestStreamArgvSeparatesOptionsFromTarget(t *testing.T) {
	tr, _ := New(Options{Kind: KindSSH, Target: "me@box", ConnectTimeout: 1500 * time.Millisecond})
	argv := tr.(Streamer).StreamArgv(Command{Script: "exec agent"})
	i := slices.Index(argv, "--")
	if i < 0 || argv[i+1] != "me@box" || len(argv) != i+3 || !slices.Contains(argv, "BatchMode=yes") || !slices.Contains(argv, "ConnectTimeout=2") {
		t.Fatalf("argv = %q", argv)
	}
}

func TestNewRejectsUnsafeTargets(t *testing.T) {
	for _, target := range []string{"", "-oProxyCommand=id", "a b", "a\nb"} {
		if _, err := New(Options{Kind: KindSSH, Target: target}); err == nil {
			t.Errorf("target %q accepted", target)
		}
	}
	if _, err := New(Options{Kind: "telnet", Target: "box"}); err == nil {
		t.Error("unknown transport accepted")
	}
}
