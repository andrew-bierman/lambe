//go:build unix

package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/worker/sshtest"
)

func TestMain(m *testing.M) {
	sshtest.Main()
	os.Exit(m.Run())
}

const hostile = "it's \"$HOME\" `id` $(id)\n;\\ é"

// eachShell runs test once per available shell, serving as the host's sh.
// LAMBE_TEST_SH names one more, such as a build of macOS's bash 3.2.
func eachShell(t *testing.T, test func(*testing.T, *sshtest.Server)) {
	t.Helper()
	names := []string{"bash", "dash", "sh"}
	if extra := os.Getenv("LAMBE_TEST_SH"); extra != "" {
		names = append(names, extra)
	}
	for _, name := range names {
		t.Run(filepath.Base(name), func(t *testing.T) {
			shell, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("no %s", name)
			}
			test(t, sshtest.Install(t, shell))
		})
	}
}

func testHost(t *testing.T, edit func(*config.Host, *Options)) *Host {
	t.Helper()
	tr, err := remote.New(remote.Options{Kind: remote.KindSSH, Target: "box"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Host{Name: "box", WorkspaceRoot: "~/work spaces"}
	opts := Options{
		Transport: tr.(remote.Streamer), HookTimeout: 20 * time.Second, StopGrace: time.Second,
		Log: slog.New(slog.DiscardHandler),
	}
	if edit != nil {
		edit(&cfg, &opts)
	}
	h, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func ensure(t *testing.T, h *Host, key string, hook string) *symphony.Workspace {
	t.Helper()
	ws, err := h.Ensure(t.Context(), key, map[symphony.HookName]string{symphony.HookAfterCreate: hook})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil { //nolint:gosec // G703: test file
		t.Fatal(err)
	}
}

func read(path string) string {
	data, _ := os.ReadFile(path) //nolint:gosec // G304: test file
	return strings.TrimSpace(string(data))
}

func exists(path string) bool {
	_, err := os.Lstat(path) //nolint:gosec // G703: test file
	return err == nil
}

func pidFrom(t *testing.T, path string) int {
	t.Helper()
	sshtest.Eventually(t, path, func() bool { return read(path) != "" })
	pid, err := strconv.Atoi(read(path))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: a pid
	return len(out) > 0 && out[0] != 'Z'
}

func TestEnsureMatchesLocalSemantics(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		ws := ensure(t, h, hostile, "echo ran >>marker; pwd -P >where")
		if !ws.IsNew || ws.Key != symphony.SanitizeKey(hostile) {
			t.Fatalf("workspace = %+v", ws)
		}
		home, _ := filepath.EvalSymlinks(srv.Home)
		if want := filepath.Join(home, "work spaces", ws.Key); ws.Dir != want || read(ws.Dir+"/where") != want {
			t.Fatalf("dir = %q, hook ran in %q, want %q", ws.Dir, read(ws.Dir+"/where"), want)
		}
		again := ensure(t, h, hostile, "echo ran >>marker")
		if again.IsNew || again.Dir != ws.Dir || read(ws.Dir+"/marker") != "ran" {
			t.Fatalf("reused workspace = %+v, marker %q", again, read(ws.Dir+"/marker"))
		}

		_, err := h.Ensure(t.Context(), "bad", map[symphony.HookName]string{symphony.HookAfterCreate: "echo why; exit 255"})
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 255 || exit.Output != "why" || errors.Is(err, remote.ErrUnreachable) {
			t.Fatalf("failed after_create = %v", err)
		}
		root := filepath.Dir(ws.Dir)
		if exists(filepath.Join(root, "bad")) {
			t.Fatal("failed after_create left its workspace")
		}
		if ws := ensure(t, h, "bad", ""); !ws.IsNew {
			t.Fatal("creation not retried after a failed hook")
		}

		write(t, filepath.Join(root, "file"), "")
		if err := os.Symlink(ws.Dir, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"file", "link"} {
			if _, err := h.Ensure(t.Context(), key, nil); err == nil || !strings.Contains(err.Error(), "not a directory") {
				t.Errorf("Ensure(%s) = %v", key, err)
			}
			if err := h.Remove(t.Context(), key, nil); err == nil || !exists(filepath.Join(root, key)) {
				t.Errorf("Remove(%s) = %v", key, err)
			}
		}
	})
}

func TestHookTimeoutKillsTheRemoteGroup(t *testing.T) {
	eachShell(t, func(t *testing.T, _ *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		ws := ensure(t, h, "k", "")
		short := h.WithHookTimeout(time.Second)
		started := time.Now()
		err := short.RunBeforeRun(t.Context(), ws.Dir, map[symphony.HookName]string{
			symphony.HookBeforeRun: "trap '' TERM; sleep 60 & echo $! >child; echo $$ >self; echo partial; wait",
		})
		if !errors.Is(err, ErrTimeout) || !strings.Contains(err.Error(), "timed out after 1s") || !strings.HasSuffix(err.Error(), ": partial") {
			t.Fatalf("error = %v", err)
		}
		if took := time.Since(started); took > 15*time.Second {
			t.Fatalf("timeout took %s", took)
		}
		for _, name := range []string{"child", "self"} {
			if pid := pidFrom(t, ws.Dir+"/"+name); alive(pid) {
				t.Errorf("%s %d survived the timeout", name, pid)
			}
		}

		// A finished hook's background processes go too, as they do locally.
		if err := h.RunBeforeRun(t.Context(), ws.Dir, map[symphony.HookName]string{
			symphony.HookBeforeRun: "sleep 60 & echo $! >left",
		}); err != nil {
			t.Fatal(err)
		}
		if pid := pidFrom(t, ws.Dir+"/left"); alive(pid) {
			t.Errorf("background process %d survived its hook", pid)
		}
	})
}

func TestInterruptedCreationStartsOver(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		for _, offline := range []bool{false, true} {
			h := testHost(t, nil)
			key := "k" + strconv.FormatBool(offline)
			dir := filepath.Join(srv.Home, "work spaces", key)
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() {
				_, err := h.Ensure(ctx, key, map[symphony.HookName]string{
					symphony.HookAfterCreate: "echo partial >half; echo $$ >self; sleep 60",
				})
				result <- err
			}()
			hook := pidFrom(t, dir+"/self")
			if offline { // the abandoned hook cannot be stopped yet
				srv.SetDown(t, true)
			}
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled Ensure = %v", err)
			}
			if alive(hook) != offline {
				t.Fatalf("offline %v: hook alive = %v", offline, alive(hook))
			}
			if offline {
				srv.SetDown(t, false)
			}
			if _, err := h.Run(t.Context(), Command{Dir: mustReal(t, dir), Script: "true", Timeout: time.Minute}); err == nil {
				t.Fatal("ran a command in an incomplete workspace")
			}
			ws := ensure(t, h, key, "echo whole >done")
			if !ws.IsNew || exists(dir+"/half") || read(dir+"/done") != "whole" || alive(hook) {
				t.Fatalf("offline %v: interrupted creation reused: %+v", offline, ws)
			}
		}
	})
}

func mustReal(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestEnvironmentReachesHooksButNotArgv(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		t.Setenv("DAEMON_ONLY", "leak-canary")
		// Login profiles commonly reset PATH and print things.
		write(t, srv.Home+"/.profile", "PATH=/usr/bin:/bin\necho profile noise\nread stolen\n")
		h := testHost(t, func(c *config.Host, _ *Options) {
			c.Env = []string{"PATH=/host/bin:/usr/bin:/bin", "SECRET=s3cr3t-" + hostile}
		})
		ws := ensure(t, h, "k", `printf %s "$SECRET" >secret; printf %s "$PATH" >path; env >all`)
		if got, _ := os.ReadFile(ws.Dir + "/secret"); string(got) != "s3cr3t-"+hostile {
			t.Errorf("hook env = %q", got)
		}
		if got := read(ws.Dir + "/path"); got != "/host/bin:/usr/bin:/bin" {
			t.Errorf("hook PATH = %q", got)
		}
		out, err := h.Run(t.Context(), Command{
			Dir: ws.Dir, Script: `echo "$ID"; kill -INT $$; echo survived`, Env: []string{"ID=issue-s3cr3t"}, Timeout: time.Minute,
		})
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 128+int(syscall.SIGINT) || !strings.Contains(out, "issue-s3cr3t") {
			t.Errorf("command = %q, %v; SIGINT must keep its default action", out, err)
		}

		agent, err := h.PrepareAgent(t.Context(), ws.Dir, []string{"TOKEN=s3cr3t-" + hostile})
		if err != nil {
			t.Fatal(err)
		}
		got := launch(t, agent, "protocol input", "sh", "-c", `cat; printf '<%s>' "$SECRET" "$TOKEN" "$PATH" "$1"; pwd -P; env >all-agent`, "sh", hostile)
		want := "protocol input<s3cr3t-" + hostile + "><s3cr3t-" + hostile + "></host/bin:/usr/bin:/bin><" + hostile + ">" + ws.Dir + "\n"
		if got != want {
			t.Errorf("agent stdout = %q\nwant %q", got, want)
		}
		if env := read(ws.Dir+"/all") + read(ws.Dir+"/all-agent"); strings.Contains(env, "leak-canary") || strings.Contains(env, "LAMBE_HOST_ENV") {
			t.Errorf("environment leaked: %s", env)
		}
		for _, c := range srv.Clients(t) {
			if strings.Contains(strings.Join(c.Argv, " "), "s3cr3t") {
				t.Fatalf("secret in argv of a client")
			}
		}
		// The stored environment is gone once the agent has started.
		_ = filepath.WalkDir(filepath.Join(srv.Home, "work spaces", ".lambe+control"), func(path string, _ os.DirEntry, _ error) error { //nolint:gosec // G703: test directory
			if strings.Contains(read(path), "s3cr3t") {
				t.Errorf("secret left in %s", path)
			}
			return nil
		})
	})
}

// launch runs argv as agent to completion and returns its stdout.
func launch(t *testing.T, agent *Agent, stdin string, argv ...string) string {
	t.Helper()
	line := agent.Argv(argv)
	cmd := exec.CommandContext(t.Context(), line[0], line[1:]...) //nolint:gosec // G204: the fake client
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agent: %v\n%s", err, stderr.String())
	}
	return string(out)
}

// startAgent launches a long-lived agent that records its pid.
func startAgent(t *testing.T, h *Host, ws *symphony.Workspace, body string) (*Agent, *exec.Cmd, int) {
	t.Helper()
	pidFile := ws.Dir + "/pid"
	_ = os.Remove(pidFile)
	agent, err := h.PrepareAgent(t.Context(), ws.Dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	line := agent.Argv([]string{"sh", "-c", body + "\necho $$ >pid; while :; do sleep 1; done"})
	cmd := exec.Command(line[0], line[1:]...) //nolint:gosec // G204: the fake client
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = h.StopAgent(context.Background(), ws.Key)
	})
	return agent, cmd, pidFrom(t, pidFile)
}

func TestStopAgentEndsAnOrphan(t *testing.T) {
	eachShell(t, func(t *testing.T, _ *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		ws := ensure(t, h, "k", "")
		if err := h.StopAgent(t.Context(), "k"); err != nil {
			t.Fatalf("nothing recorded: %v", err)
		}
		for name, body := range map[string]string{"cooperative": "", "stubborn": "trap '' TERM; sleep 77 & echo $! >child"} {
			agent, client, pid := startAgent(t, h, ws, body)
			_ = client.Process.Kill()
			_ = client.Wait()
			if !alive(pid) {
				t.Fatalf("%s agent died with its client; the test proves nothing", name)
			}
			if state, err := agent.Stop(t.Context()); err != nil || state != AgentStopped {
				t.Fatalf("%s: stop = %v, %v", name, state, err)
			}
			if alive(pid) {
				t.Fatalf("%s agent survived", name)
			}
			if state, err := agent.Stop(t.Context()); err != nil || state != AgentNone {
				t.Fatalf("%s: second stop = %v, %v", name, state, err)
			}
		}
		if pid := pidFrom(t, ws.Dir+"/child"); alive(pid) {
			t.Error("agent's child survived")
		}
	})
}

// noProc makes the script identify processes with ps, as it must on macOS.
type noProc struct{ remote.Streamer }

func hideProc(cmd remote.Command) remote.Command {
	cmd.Script = strings.ReplaceAll(cmd.Script, "/proc/", "/nonexistent/")
	return cmd
}

func (n noProc) Run(ctx context.Context, cmd remote.Command) (remote.Result, error) {
	return n.Streamer.Run(ctx, hideProc(cmd))
}

func (n noProc) StreamArgv(cmd remote.Command) []string { return n.Streamer.StreamArgv(hideProc(cmd)) }

func TestStopAgentLeavesReusedPidsAlone(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		t.Run("proc", func(t *testing.T) { testReusedPids(t, srv, testHost(t, nil)) })
		t.Run("ps", func(t *testing.T) {
			testReusedPids(t, srv, testHost(t, func(_ *config.Host, o *Options) { o.Transport = noProc{o.Transport} }))
		})
	})
}

func testReusedPids(t *testing.T, srv *sshtest.Server, h *Host) {
	t.Helper()
	ws := ensure(t, h, "k", "")
	agent, _, pid := startAgent(t, h, ws, "")
	record := filepath.Join(srv.Home, "work spaces", ".lambe+control", "agent", "k", agent.id)
	pgid, identity, _ := strings.Cut(read(record), "\n")
	if group, err := syscall.Getpgid(pid); err != nil || strconv.Itoa(group) != pgid {
		t.Fatalf("recorded group %s, agent's is %d (%v)", pgid, group, err)
	}
	write(t, record, pgid+"\n"+identity+"0\n")
	if state, err := agent.Stop(t.Context()); err != nil || state != AgentExited {
		t.Fatalf("stop = %v, %v", state, err)
	}
	if !alive(pid) || exists(record) {
		t.Fatalf("alive %v, record kept %v", alive(pid), exists(record))
	}
	if err := proc.Kill(pid, syscall.SIGKILL); err != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	// A leader's exit does not hide the rest of its group.
	agent, _, pid = startAgent(t, h, ws, "sleep 78 & echo $! >child")
	child := pidFrom(t, ws.Dir+"/child")
	_ = syscall.Kill(pid, syscall.SIGKILL)
	sshtest.Eventually(t, "leader exit", func() bool { return !alive(pid) })
	if state, err := agent.Stop(t.Context()); err != nil || state != AgentStopped || alive(child) {
		t.Fatalf("stop = %v, %v; child alive %v", state, err, alive(child))
	}
}

func TestLaunchIsExclusive(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		ws := ensure(t, h, "k", "")
		first, _, pid := startAgent(t, h, ws, "")
		try := func(a *Agent) string {
			line := a.Argv([]string{"sh", "-c", "echo launched >second"})
			out, err := exec.CommandContext(t.Context(), line[0], line[1:]...).CombinedOutput() //nolint:gosec // G204: the fake client
			if err == nil || exists(ws.Dir+"/second") {
				t.Fatalf("second launch ran: %s", out)
			}
			return string(out)
		}
		if out := try(first); !strings.Contains(out, "already running") {
			t.Errorf("repeated launch: %s", out)
		}
		// A launch permitted before the agent started is just as exclusive.
		ticket := filepath.Join(srv.Home, "work spaces", ".lambe+control", "env", "k", "STALE")
		if err := os.MkdirAll(filepath.Dir(ticket), 0o700); err != nil { //nolint:gosec // G703: test directory
			t.Fatal(err)
		}
		write(t, ticket, "")
		if out := try(&Agent{host: h, dir: ws.Dir, id: "STALE"}); !strings.Contains(out, "already running") {
			t.Errorf("competing launch: %s", out)
		}
		if !alive(pid) {
			t.Fatal("refused launch disturbed the running agent")
		}

		second, err := h.PrepareAgent(t.Context(), ws.Dir, nil)
		if err != nil || alive(pid) {
			t.Fatalf("prepare: %v; previous agent alive %v", err, alive(pid))
		}
		if state, err := first.Stop(t.Context()); err != nil || state != AgentNone {
			t.Fatalf("stale stop = %v, %v", state, err)
		}
		if got := launch(t, second, "", "echo", "ok"); got != "ok\n" {
			t.Fatalf("launch after a stale stop = %q", got)
		}
		if out := try(second); !strings.Contains(out, "already used") {
			t.Errorf("reused launch: %s", out)
		}
		if state, err := second.Stop(t.Context()); err != nil || state != AgentNone {
			t.Errorf("stop after refused launch = %v, %v", state, err)
		}
		third, err := h.PrepareAgent(t.Context(), ws.Dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.StopAgent(t.Context(), "k"); err != nil {
			t.Fatal(err)
		}
		if out := try(third); !strings.Contains(out, "revoked") {
			t.Errorf("launch after stop: %s", out)
		}
	})
}

func TestRemove(t *testing.T) {
	eachShell(t, func(t *testing.T, srv *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		if err := h.Remove(t.Context(), "k", nil); err != nil {
			t.Fatalf("no root: %v", err)
		}
		if exists(srv.Home + "/work spaces") {
			t.Error("Remove created the workspace root")
		}
		ws := ensure(t, h, "k", "")
		_, _, pid := startAgent(t, h, ws, "")
		if err := h.Remove(t.Context(), "k", map[symphony.HookName]string{
			symphony.HookBeforeRemove: "echo ran >../hook; exit 3",
		}); err != nil {
			t.Fatal(err)
		}
		if exists(ws.Dir) || read(filepath.Dir(ws.Dir)+"/hook") != "ran" || alive(pid) {
			t.Fatalf("workspace left %v, hook %q, agent alive %v", exists(ws.Dir), read(filepath.Dir(ws.Dir)+"/hook"), alive(pid))
		}
		if err := h.Remove(t.Context(), "k", nil); err != nil {
			t.Fatalf("already removed: %v", err)
		}
	})
}

func TestUnreachableHost(t *testing.T) {
	srv := sshtest.Install(t, "")
	h := testHost(t, nil)
	ws := ensure(t, h, "k", "")
	srv.SetDown(t, true)
	hooks := map[symphony.HookName]string{symphony.HookBeforeRun: "true"}
	for name, op := range map[string]func() error{
		"ensure":  func() error { _, err := h.Ensure(t.Context(), "k", nil); return err },
		"remove":  func() error { return h.Remove(t.Context(), "k", nil) },
		"hook":    func() error { return h.RunBeforeRun(t.Context(), ws.Dir, hooks) },
		"stop":    func() error { return h.StopAgent(t.Context(), "k") },
		"prepare": func() error { _, err := h.PrepareAgent(t.Context(), ws.Dir, nil); return err },
		"run": func() error {
			_, err := h.Run(t.Context(), Command{Dir: ws.Dir, Script: "true", Timeout: time.Second})
			return err
		},
	} {
		if err := op(); !errors.Is(err, remote.ErrUnreachable) {
			t.Errorf("%s = %v", name, err)
		}
	}
}

// TestKilledClientIsALostConnection covers an ssh client ended from outside,
// for example by the kernel's out-of-memory killer.
func TestKilledClientIsALostConnection(t *testing.T) {
	srv := sshtest.Install(t, "")
	h := testHost(t, nil)
	ws := ensure(t, h, "k", "")
	result := make(chan error, 1)
	go func() {
		_, err := h.Run(context.Background(), Command{Dir: ws.Dir, Script: "echo $$ >self; sleep 60", Timeout: time.Minute})
		result <- err
	}()
	command := pidFrom(t, ws.Dir+"/self")
	clients := srv.Clients(t)
	if err := syscall.Kill(clients[len(clients)-1].PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, remote.ErrUnreachable) {
		t.Fatalf("error = %v", err)
	}
	if _, err := h.Run(t.Context(), Command{Dir: ws.Dir, Script: "true", Timeout: time.Minute}); err != nil {
		t.Fatalf("next operation: %v", err)
	}
	if alive(command) {
		t.Fatal("next operation left the abandoned command running")
	}
}

// TestTruncatedRecordDoesNotBlockTheWorkspace simulates a worker host that
// lost power: the record's rename survived but its contents did not.
func TestTruncatedRecordDoesNotBlockTheWorkspace(t *testing.T) {
	eachShell(t, func(t *testing.T, _ *sshtest.Server) {
		t.Helper()
		h := testHost(t, nil)
		ws := ensure(t, h, "k", "")
		for _, content := range []string{"", "123"} {
			for _, slot := range []string{"op", "agent"} {
				dir := filepath.Join(filepath.Dir(ws.Dir), ".lambe+control", slot, "k")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(dir, "OLDNONCE"), content)
			}
			if _, err := h.Run(t.Context(), Command{Dir: ws.Dir, Script: "true", Timeout: time.Minute}); err != nil {
				t.Fatalf("record %q: run: %v", content, err)
			}
			agent, _, pid := startAgent(t, h, ws, "")
			if state, err := agent.Stop(t.Context()); err != nil || state != AgentStopped || alive(pid) {
				t.Fatalf("record %q: stop = %v, %v", content, state, err)
			}
		}
	})
}

func TestLargeOutputKeepsTheVerdict(t *testing.T) {
	sshtest.Install(t, "")
	h := testHost(t, nil)
	ws := ensure(t, h, "k", "")
	_, err := h.Run(t.Context(), Command{Dir: ws.Dir, Script: "head -c 9000000 /dev/zero; exit 4", Timeout: time.Minute})
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 4 {
		t.Fatalf("error = %.200v", err)
	}
}

func TestInvalidInputIsRefusedBeforeConnecting(t *testing.T) {
	srv := sshtest.Install(t, "")
	h := testHost(t, nil)
	for _, dir := range []string{"/x/..", "/", "/x/a b"} {
		if _, err := h.PrepareAgent(t.Context(), dir, nil); err == nil {
			t.Errorf("dir %q accepted", dir)
		}
	}
	if _, err := h.PrepareAgent(t.Context(), "/x/k", []string{"BAD NAME=s3cr3t"}); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("bad name: %v", err)
	}
	if n := len(srv.Clients(t)); n != 0 {
		t.Errorf("%d connections made", n)
	}
	ws := ensure(t, h, "k", "")
	if _, err := h.PrepareAgent(t.Context(), "/elsewhere/k", nil); err == nil || !strings.Contains(err.Error(), "is not the workspace") {
		t.Errorf("foreign directory for %s: %v", ws.Dir, err)
	}
}

func TestStartupOutputCannotForgeResults(t *testing.T) {
	tests := []struct {
		name, stdout string
		done         bool
	}{
		{"noise before the result", "motd\n@lambe hook exit 0\n@lambe done\n", true},
		{"cut off result", "@lambe hook exit 0\n@lambe done", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := testHost(t, func(_ *config.Host, o *Options) { o.Transport = canned{stdout: tt.stdout} })
			_, err := h.Run(t.Context(), Command{Dir: "/x/k", Script: "true", Timeout: time.Second})
			if (err == nil) != tt.done {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// canned is a transport whose connection drops after fixed output.
type canned struct{ stdout string }

func (c canned) Run(context.Context, remote.Command) (remote.Result, error) {
	return remote.Result{Stdout: []byte(c.stdout), ExitCode: 255}, remote.ErrUnreachable
}
func (canned) StreamArgv(remote.Command) []string { return nil }
