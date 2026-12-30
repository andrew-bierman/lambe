package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/stateapi"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// hostReply is what a fake host answers: output of its lambe, or an error.
type hostReply struct {
	stdout string
	err    error
	hang   bool
}

type replyTransport struct{ hostReply }

func (r replyTransport) Run(ctx context.Context, cmd remote.Command) (remote.Result, error) {
	if r.hang {
		<-ctx.Done()
		return remote.Result{}, ctx.Err()
	}
	return remote.Result{Stdout: []byte("noise\n" + cmd.Args[1] + "\n" + r.stdout)}, r.err
}

func dialReplies(replies map[string]hostReply) hostqueue.Dialer {
	return func(host config.Host, _ time.Duration) (remote.Transport, error) {
		return replyTransport{replies[host.Name]}, nil
	}
}

// noDial fails the test when a local-only call reaches for another host.
func noDial(t *testing.T) hostqueue.Dialer {
	t.Helper()
	return func(host config.Host, _ time.Duration) (remote.Transport, error) {
		t.Errorf("host %s was contacted", host.Name)
		return nil, fmt.Errorf("unexpected")
	}
}

// useHosts isolates the environment and selects a config with these hosts.
func useHosts(t *testing.T, yaml string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("LAMBE_STATE_DIR", t.TempDir())
	path := filepath.Join(home, "lambe.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAMBE_CONFIG", path)
	t.Chdir(home)
}

// writeLiveRun publishes a live snapshot with one active run in stateDir.
func writeLiveRun(t *testing.T, stateDir, issue string) {
	t.Helper()
	pid := os.Getpid()
	identity, err := proc.ProcessIdentity(pid)
	if err != nil || identity == "" {
		t.Skip("process identity unavailable")
	}
	body, err := json.Marshal(daemon.LiveSnapshot{PID: pid, Identity: identity, Runs: []daemon.LiveRun{
		{Progress: symphony.Progress{IssueID: issue, Phase: "running", Title: "Title of " + issue}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateapi.LiveDir(stateDir), 0o700); err != nil { //nolint:gosec // G703: test temp dir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateapi.LiveDir(stateDir), "lambe.json"), body, 0o600); err != nil { //nolint:gosec // G703: test temp dir
		t.Fatal(err)
	}
}

func decodeQueues(t *testing.T, data string) []globalQueue {
	t.Helper()
	var queues []globalQueue
	if err := json.Unmarshal([]byte(data), &queues); err != nil {
		t.Fatalf("%v in %s", err, data)
	}
	return queues
}

const threeHosts = `hosts:
  - {name: zeta, transport: ssh}
  - {name: down, transport: ssh}
  - {name: alpha, transport: rex}
`

func TestGlobalAddsHostsAfterLocalInConfigOrder(t *testing.T) {
	useHosts(t, threeHosts)
	writeLiveRun(t, os.Getenv("LAMBE_STATE_DIR"), "LOCAL-1")
	dial := dialReplies(map[string]hostReply{
		"zeta":  {stdout: `[{"state_dir":"/z","instance":"lambe","machine":"zeta-hw","rows":[{"id":"Z-1","blocked":true}]}]`},
		"down":  {err: fmt.Errorf("ssh down: %w: refused", remote.ErrUnreachable)},
		"alpha": {stdout: `[{"state_dir":"/a","instance":"lambe","rows":[]}]`},
	})
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"all", []string{"--all-hosts"}, []string{"", "zeta", "down", "alpha"}},
		{"named hosts keep config order", []string{"--host", "alpha", "--host", "zeta", "--host", "alpha"}, []string{"", "zeta", "alpha"}},
		{"both flags", []string{"--host", "alpha", "--all-hosts"}, []string{"", "zeta", "down", "alpha"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := runGlobalWith(append(tt.args, "--json"), &out, dial); err != nil {
				t.Fatal(err)
			}
			var hosts []string
			for _, q := range decodeQueues(t, out.String()) {
				hosts = append(hosts, q.Host)
				if down := q.Host == "down"; down != (q.ErrorKind == hostqueue.KindOffline) {
					t.Errorf("queue = %+v", q)
				}
			}
			if !slices.Equal(hosts, tt.want) {
				t.Fatalf("hosts = %q", hosts)
			}
			if slices.Contains(tt.want, "down") && !strings.Contains(out.String(), `{"host":"down","state_dir":"","instance":"","rows":[],"error":`) {
				t.Errorf("unavailable host shape: %s", out.String())
			}
		})
	}
	var out bytes.Buffer
	if err := runGlobalWith([]string{"--all-hosts"}, &out, dial); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("table:\n%s", out.String())
	}
	for i, want := range [][]string{{"HOST"}, {"live state API"}, {"LOCAL-1", "running"}, {"zeta ", "Z-1", "blocked"}, {"down ", "unavailable", "refused"}, {"alpha ", "empty"}} {
		for _, text := range want {
			if !strings.Contains(lines[i], text) {
				t.Errorf("line %d lacks %q: %s", i, text, lines[i])
			}
		}
	}
	if strings.Contains(out.String(), "zeta-hw") {
		t.Errorf("table shows the reported machine instead of the configured host:\n%s", out.String())
	}
}

func TestGlobalSlowHostDoesNotHoldOthers(t *testing.T) {
	useHosts(t, threeHosts)
	writeLiveRun(t, os.Getenv("LAMBE_STATE_DIR"), "LOCAL-1")
	var out bytes.Buffer
	err := runGlobalWith([]string{"--all-hosts", "--json", "--timeout", "100ms"}, &out, dialReplies(map[string]hostReply{
		"zeta": {hang: true}, "down": {hang: true}, "alpha": {stdout: `[{"state_dir":"/a","rows":[]}]`},
	}))
	if err != nil {
		t.Fatal(err)
	}
	queues := decodeQueues(t, out.String())
	if len(queues) != 4 || len(queues[0].Runs) != 1 || queues[1].ErrorKind != hostqueue.KindTimeout ||
		queues[2].ErrorKind != hostqueue.KindTimeout || queues[3].Error != "" {
		t.Fatalf("queues = %+v", queues)
	}
}

func TestGlobalCleansHostileHostText(t *testing.T) {
	useHosts(t, "hosts:\n  - {name: box, transport: ssh}\n")
	evil := "\x1b]0;x\x07\u009b2J\u202e\nnew\trow"
	for name, reply := range map[string]hostReply{
		"queue": {stdout: string(mustJSON(t, []map[string]any{{
			"host": evil, "state_dir": evil, "instance": evil, "machine": evil, "config_path": evil, "error": evil,
			"rows": []map[string]any{{"id": "R" + evil, "title": evil, "reason": evil, "blockers": []map[string]any{{"id": "B", "title": evil}}}},
			"runs": []map[string]any{{"id": "A" + evil, "title": evil, "phase": evil, "workflow": evil}},
		}}))},
		"error": {err: fmt.Errorf("ssh box: %w: %s", remote.ErrUnreachable, evil)},
	} {
		t.Run(name, func(t *testing.T) {
			var table, asJSON bytes.Buffer
			if err := runGlobalWith([]string{"--all-hosts"}, &table, dialReplies(map[string]hostReply{"box": reply})); err != nil {
				t.Fatal(err)
			}
			if strings.ContainsAny(table.String(), "\x1b\x07\u009b\u202e") {
				t.Errorf("control characters in table: %q", table.String())
			}
			for _, line := range strings.Split(strings.TrimSpace(table.String()), "\n")[1:] {
				if !strings.HasPrefix(line, "box ") {
					t.Errorf("remote text started a line: %q", line)
				}
			}
			if err := runGlobalWith([]string{"--all-hosts", "--json"}, &asJSON, dialReplies(map[string]hostReply{"box": reply})); err != nil {
				t.Fatal(err)
			}
			q := decodeQueues(t, asJSON.String())[0]
			text := q.StateDir + q.Instance + q.Machine + q.ConfigPath + q.Error
			for _, run := range q.Runs {
				text += run.Title + run.Phase + run.Workflow
			}
			for _, row := range q.Rows {
				text += row.Title + row.Reason + row.Blockers[0].Title
			}
			if q.Host != "box" || strings.ContainsAny(text, "\x1b\x07\u009b\u202e") {
				t.Errorf("queue = %q", text)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestGlobalWithoutHostFlagsIsUnchanged(t *testing.T) {
	configs := map[string]string{
		"no hosts":         "",
		"configured hosts": threeHosts,
		"invalid config":   "hosts: 7\nnonsense: [",
	}
	for name, yaml := range configs {
		t.Run(name, func(t *testing.T) {
			useHosts(t, yaml)
			dir := os.Getenv("LAMBE_STATE_DIR")
			var out bytes.Buffer
			if err := runGlobalWith([]string{"--json"}, &out, noDial(t)); err != nil || out.String() != "[]\n" {
				t.Fatalf("empty: %v %q", err, out.String())
			}
			writeLiveRun(t, dir, "LOCAL-1")
			canonical, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if err := runGlobalWith([]string{"--json"}, &out, noDial(t)); err != nil {
				t.Fatal(err)
			}
			want := `[{"state_dir":"` + canonical + `","instance":"lambe","rows":[],"runs":[{"id":"LOCAL-1","title":"Title of LOCAL-1","phase":"running"}],"error":"queue readiness requires a live state API endpoint"}]` + "\n"
			if out.String() != want {
				t.Fatalf("got  %s\nwant %s", out.String(), want)
			}
			out.Reset()
			if err := runGlobalWith(nil, &out, noDial(t)); err != nil {
				t.Fatal(err)
			}
			pad := strings.Repeat(" ", len(canonical)-len("STATE DIRECTORY"))
			want = "HOST  INSTANCE  STATE DIRECTORY" + pad + "  TASK     STATE        TITLE\n" +
				"      lambe     " + canonical + "  —        unavailable  queue readiness requires a live state API endpoint\n" +
				"      lambe     " + canonical + "  LOCAL-1  running      Title of LOCAL-1\n"
			if out.String() != want {
				t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
			}
		})
	}
}

func TestGlobalHostFlagErrors(t *testing.T) {
	tests := []struct {
		name, yaml string
		args       []string
		code       int
		want       string
	}{
		{"unknown host", threeHosts, []string{"--host", "nope"}, exitUsage, `unknown host "nope"; configured hosts: zeta, down, alpha`},
		{"unknown host with all", threeHosts, []string{"--all-hosts", "--host", "nope"}, exitUsage, `unknown host "nope"`},
		{"empty host", threeHosts, []string{"--host", ""}, exitUsage, "must not be empty"},
		{"none configured", "", []string{"--all-hosts"}, exitUsage, "has no hosts list"},
		{"project", threeHosts, []string{"--project", "--all-hosts"}, exitUsage, "cannot be combined"},
		{"zero timeout", threeHosts, []string{"--all-hosts", "--timeout", "0s"}, exitUsage, "must be positive"},
		{"bad timeout", threeHosts, []string{"--all-hosts", "--timeout", "soon"}, exitUsage, "invalid value"},
		{"invalid config", "hosts: 7", []string{"--all-hosts"}, exitFailure, "configuration invalid"},
		{"missing config", threeHosts, []string{"--all-hosts", "--config", "missing.yaml"}, exitFailure, "missing.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useHosts(t, tt.yaml)
			var out, errs bytes.Buffer
			code := execute(append([]string{"global"}, tt.args...), strings.NewReader(""), &out, &errs)
			if code != tt.code || out.Len() != 0 || !strings.Contains(errs.String(), tt.want) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
			}
		})
	}
}

// Fake transport clients. Each runs the command on this machine under the
// home directory $FAKE_HOMES/<target>, after the noise a login can print.
const (
	fakeSSHClient = `#!/bin/sh
while [ "$1" != -- ]; do shift; done; shift
[ "$1" = offline ] && { echo "ssh: connect to host offline: refused" >&2; exit 255; }
unset LAMBE_CONFIG LAMBE_STATE_DIR
HOME=$FAKE_HOMES/$1; export HOME
[ "$1" = slow ] && exec sleep 60
echo '[{"state_dir":"from the login shell"}]'; echo "a login warning" >&2
exec sh -c "$2"
`
	fakeRexClient = `#!/bin/sh
while [ $# -gt 0 ]; do case $1 in
--autostart=false) shift;; --timeout) shift 2;; -S) target=$2; shift 2;; *) break;; esac; done
unset LAMBE_CONFIG LAMBE_STATE_DIR
HOME=$FAKE_HOMES/$target; export HOME; cd "$HOME" || exit 4
sub=$1; shift
case $sub in
new) while [ "$1" != -- ]; do shift; done; shift; "$@" >/dev/null 2>&1
  echo '{"session_id":"session:1","initial_windows":[{"block_ids":["block:1"]}]}';;
run) while [ "$1" != -- ]; do shift; done; shift; exec "$@";;
cp) cp -r "${4#:}" "$5";;
esac
`
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil { //nolint:gosec // G306: test executables
		t.Fatal(err)
	}
}

func TestGlobalStopsSlowClient(t *testing.T) {
	useHosts(t, "hosts:\n  - {name: box, transport: ssh, target: slow}\n")
	clients := t.TempDir()
	writeScript(t, filepath.Join(clients, "ssh"), fakeSSHClient)
	t.Setenv("PATH", clients+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HOMES", t.TempDir())
	var out, errs bytes.Buffer
	start := time.Now()
	code := execute([]string{"global", "--host", "box", "--timeout", "300ms"}, strings.NewReader(""), &out, &errs)
	if code != exitOK || !strings.Contains(out.String(), "no answer within 300ms") || time.Since(start) > 30*time.Second {
		t.Fatalf("code=%d after %s: %s%s", code, time.Since(start), out.String(), errs.String())
	}
}

// TestGlobalQueriesRealBinaryOnFakeHosts runs the built lambe as each host's
// own binary, found only through that host's login profile.
func TestGlobalQueriesRealBinaryOnFakeHosts(t *testing.T) {
	if testing.Short() {
		t.Skip("-short skips building the binary")
	}
	bin := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "lambe"), ".") // #nosec G204 -- fixed package build in test.
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	useHosts(t, `hosts:
  - {name: studio, transport: ssh, target: studio-ssh, lambe: fakehost-lambe, state_dirs: ["~/my queues", "~/other"]}
  - {name: gone, transport: ssh, target: offline}
  - {name: mini, transport: rex, target: mini-rex, lambe: "~/bin/fakehost-lambe"}
  - {name: bare, transport: ssh, target: bare, lambe: fakehost-lambe}
  - {name: old, transport: ssh, target: old, lambe: ~/old-lambe}
`)
	clients, homes := t.TempDir(), t.TempDir()
	write := func(path, body string) { writeScript(t, path, body) }
	write(filepath.Join(clients, "ssh"), fakeSSHClient)
	write(filepath.Join(clients, "rex"), fakeRexClient)
	for _, target := range []string{"studio-ssh", "mini-rex", "bare", "old"} {
		home := filepath.Join(homes, target)
		// A profile that prints, leaves a job holding its output, and is the
		// only place that puts lambe on PATH. The host's config lists hosts
		// too, which a query must never follow.
		write(filepath.Join(home, ".profile"), "echo '[{\"state_dir\":\"from the profile\"}]'\nprintf 'no newline'\necho oops >&2\nsleep 5 &\nPATH=\"$HOME/bin:$PATH\"\n")
		write(filepath.Join(home, ".config", "lambe", "config.yaml"), "hosts:\n  - {name: loop, transport: ssh, target: studio-ssh}\n")
		if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"studio-ssh", "mini-rex"} {
		if err := os.Symlink(filepath.Join(bin, "lambe"), filepath.Join(homes, target, "bin", "fakehost-lambe")); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(homes, "old", "old-lambe"), "#!/bin/sh\necho 'lambe: flag provided but not defined: -json' >&2\nexit 2\n")
	t.Setenv("PATH", clients+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HOMES", homes)
	writeLiveRun(t, os.Getenv("LAMBE_STATE_DIR"), "LOCAL-1")
	writeLiveRun(t, filepath.Join(homes, "studio-ssh", "my queues"), "STUDIO-1")
	writeLiveRun(t, filepath.Join(homes, "studio-ssh", "other"), "STUDIO-2")
	writeLiveRun(t, filepath.Join(homes, "mini-rex", ".local", "state", "lambe"), "MINI-1")

	var out, errs bytes.Buffer
	if code := execute([]string{"global", "--all-hosts", "--json", "--timeout", "60s"}, strings.NewReader(""), &out, &errs); code != exitOK || errs.Len() != 0 {
		t.Fatalf("code=%d stderr=%q", code, errs.String())
	}
	var got []string
	for _, q := range decodeQueues(t, out.String()) {
		item := q.Host + ":" + string(q.ErrorKind)
		for _, run := range q.Runs {
			item += run.ID
		}
		got = append(got, item)
		if q.Host == "old" && !strings.Contains(q.Error, "not defined: -json") {
			t.Errorf("old lambe error = %q", q.Error)
		}
	}
	want := []string{":LOCAL-1", "studio:STUDIO-1", "studio:STUDIO-2", "gone:offline", "mini:MINI-1", "bare:lambe_missing", "old:incompatible"}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q\n%s", got, want, out.String())
	}
}

func TestGlobalReadsNeedsHumanFromHosts(t *testing.T) {
	useHosts(t, "hosts:\n  - {name: new, transport: ssh}\n  - {name: old, transport: ssh}\n")
	dial := dialReplies(map[string]hostReply{
		"new": {stdout: `[{"state_dir":"/n","rows":[],"needs_human":[{"id":"N-1","reason":"a\u001bb","later":1}]}]`},
		"old": {stdout: `[{"state_dir":"/o","rows":[]}]`},
	})
	var out bytes.Buffer
	if err := runGlobalWith([]string{"--json", "--all-hosts", "--state-dir", t.TempDir()}, &out, dial); err != nil {
		t.Fatal(err)
	}
	queues := decodeQueues(t, out.String())
	if len(queues) != 2 || len(queues[0].NeedsHuman) != 1 || queues[0].NeedsHuman[0].ID != "N-1" ||
		strings.ContainsRune(queues[0].NeedsHuman[0].Reason, 0x1b) || queues[1].NeedsHuman != nil {
		t.Fatalf("queues = %+v", queues)
	}
}
