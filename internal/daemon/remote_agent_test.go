package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/andrew-bierman/lambe/internal/worker"
	"github.com/andrew-bierman/lambe/internal/worker/sshtest"
)

// fakeRemoteAgent speaks just enough of every protocol. It exists only
// on the fake remote host, so a local launch or lookup of it fails.
const fakeRemoteAgent = `#!/bin/sh
echo $$ >>pids
env >env
[ ! -e die ] || { rm die; exit 255; }
sid=$(printf '%s\n' "$*" | sed -n -E 's/.*--(session-id|resume|conversation)[ =]([^ ]*).*/\2/p')
case " $* " in
*" -p "*) ;;
*" --input-format "*) sid=${sid:-s}; echo '{"event":"init","conversation_id":"'"$sid"'","init":{"model":"fake"}}' ;;
esac
while IFS= read -r line; do
	printf '%s\n' "$line" >>received
	id=$(printf '%s\n' "$line" | sed -n -e 's/.*"id":\("[^"]*"\).*/\1/p' -e 's/.*"id":\([0-9][0-9]*\).*/\1/p')
	case $line in
	*"please hang"*) echo hanging >hanging; continue ;;
	esac
	case $line in
	*'"control_request"'*'"initialize"'*) echo '{"type":"control_response","response":{"subtype":"success","request_id":"initialize"}}' ;;
	*'"type":"user"'*)
		uuid=$(printf '%s\n' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
		echo '{"type":"system","subtype":"init","session_id":"'"$sid"'","model":"fake"}'
		echo '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"all done"}]}}'
		echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","user_message_uuids":["'"$uuid"'"],"result":"all done"}' ;;
	*'"event":"user"'*)
		echo '{"event":"step_update","step_update":{"conversation_id":"'"$sid"'","step_index":0,"state":"DONE","step_type":"user_input"}}'
		echo '{"event":"step_update","step_update":{"conversation_id":"'"$sid"'","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"all done"}}'
		echo '{"event":"result","result":{"conversation_id":"'"$sid"'","status":"SUCCESS"}}' ;;
	*'"type":"get_state"'*) echo '{"type":"response","id":'"$id"',"success":true,"data":{"sessionId":"s"}}' ;;
	*'"type":"get_session_stats"'*) echo '{"type":"response","id":'"$id"',"success":true,"data":{"sessionId":"s"}}' ;;
	*'"type":"prompt"'*)
		echo '{"type":"response","id":'"$id"',"success":true}'
		echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"all done"}]}}'
		echo '{"type":"agent_settled"}' ;;
	*'"session/new"'*) echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"sessionId":"s"}}' ;;
	*'"session/prompt"'*)
		echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"all done"}}}}'
		echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"stopReason":"end_turn"}}' ;;
	*'"jsonrpc"'*'"initialize"'*) echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"protocolVersion":1,"agentCapabilities":{}}}' ;;
	*'"initialize"'*) echo '{"id":'"$id"',"result":{}}' ;;
	*'"thread/start"'*) echo '{"id":'"$id"',"result":{"thread":{"id":"s"}}}' ;;
	*'"turn/start"'*)
		n=$((${n:-0} + 1))
		echo '{"id":'"$id"',"result":{"turn":{"id":"t'$n'","status":"inProgress"}}}'
		echo '{"method":"item/completed","params":{"threadId":"s","turnId":"t'$n'","item":{"type":"agentMessage","text":"all done"}}}'
		echo '{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t'$n'","status":"completed"}}}' ;;
	esac
done
# Outlive the client, as an agent may that is busy when its input ends.
trap '' HUP PIPE
while [ -e linger ]; do sleep 0.1; done
`

var remoteDrivers = []string{"pi", "acp", "codex-app-server", "claude", "agy", "opencode"}

type remoteFixture struct {
	srv    *sshtest.Server
	runner *harnessRunner
	dir    string
	pgids  []int
}

func newRemoteFixture(t *testing.T, driver string) *remoteFixture {
	t.Helper()
	srv := sshtest.Install(t, "")
	bin := filepath.Join(srv.Home, "agents")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "remote-agent"), []byte(fakeRemoteAgent), 0o700); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	hosts := map[string]*worker.Host{}
	for _, name := range []string{"box", "other"} {
		tr, err := remote.New(remote.Options{Kind: remote.KindSSH, Target: name})
		if err != nil {
			t.Fatal(err)
		}
		hosts[name], err = worker.New(config.Host{
			Name: name, WorkspaceRoot: "~/" + name, Env: []string{"PATH=" + bin + ":/usr/bin:/bin"},
		}, worker.Options{Transport: tr.(remote.Streamer), StopGrace: time.Second, Log: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Harness: "h", Git: config.GitIdentity{Name: "Bot"}, HarnessProfiles: map[string]config.HarnessProfile{
		"h": {Driver: driver, Command: []string{"remote-agent", "an 'arg'"}, Env: []string{"TOKEN=s3cr3t"}},
	}}
	f := &remoteFixture{srv: srv, runner: newHarnessRunner("h", cfg)}
	f.runner.persist = func(_ string, pgid int) error {
		f.pgids = append(f.pgids, pgid)
		return nil
	}
	useWorkerHosts(&Assembly{Runner: f.runner}, func(name string) (*worker.Host, error) {
		if h, ok := hosts[name]; ok {
			return h, nil
		}
		return nil, fmt.Errorf("unknown host %s", name)
	})
	f.dir = f.workspace(t, "box")
	t.Cleanup(func() { f.runner.CloseSession(context.Background(), "issue") })
	return f
}

func (f *remoteFixture) workspace(t *testing.T, host string) string {
	t.Helper()
	h, err := f.runner.hosts(host)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := h.Ensure(t.Context(), "issue", nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws.Dir
}

func (f *remoteFixture) turn(ctx context.Context, turn int, prompt string) (symphony.TurnResult, error) {
	return f.runner.RunTurn(ctx, symphony.TurnRequest{
		SessionID: "issue", Issue: tracker.Issue{ID: "issue"}, Attempt: 1, Turn: turn, Prompt: prompt, Host: "box", Workspace: f.dir,
	})
}

func (f *remoteFixture) mustTurn(t *testing.T, turn int) symphony.TurnResult {
	t.Helper()
	res, err := f.turn(t.Context(), turn, "work")
	if err != nil || !res.Settled || res.Output != "all done" {
		t.Fatalf("turn %d = %+v, %v", turn, res, err)
	}
	return res
}

// agents returns the pids of the agents started in dir.
func agentPIDs(t *testing.T, dir string) []int {
	t.Helper()
	var out []int
	for _, field := range strings.Fields(readFile(dir + "/pids")) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pid)
	}
	return out
}

func readFile(path string) string {
	data, _ := os.ReadFile(path) //nolint:gosec // G304: test file
	return string(data)
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// expectGone fails when pid is still running. Its parent, the fake sshd's
// shell or init, may take a moment to reap it.
func expectGone(t *testing.T, pid int) {
	t.Helper()
	sshtest.Eventually(t, fmt.Sprintf("agent %d to be gone", pid), func() bool { return syscall.Kill(pid, 0) != nil })
}

func eachRemoteDriver(t *testing.T, test func(*testing.T, *remoteFixture)) {
	t.Helper()
	for _, driver := range remoteDrivers {
		t.Run(driver, func(t *testing.T) { test(t, newRemoteFixture(t, driver)) })
	}
}

// A run's own env settings reach the agent on its host, over the profile's.
func TestRemoteAgentGetsTheRunEnvironment(t *testing.T) {
	f := newRemoteFixture(t, "claude")
	res, err := f.runner.RunTurn(t.Context(), symphony.TurnRequest{
		SessionID: "issue", Issue: tracker.Issue{ID: "issue"}, Attempt: 1, Turn: 1, Prompt: "work", Host: "box", Workspace: f.dir,
		Run: &symphony.RunSettings{Env: []string{"LOG_LEVEL=debug", "TOKEN=override"}},
	})
	if err != nil || !res.Settled {
		t.Fatalf("turn = %+v, %v", res, err)
	}
	env := "\n" + readFile(f.dir+"/env")
	for _, want := range []string{"LOG_LEVEL=debug", "TOKEN=override", "GIT_AUTHOR_NAME=Bot"} {
		if !strings.Contains(env, "\n"+want+"\n") {
			t.Errorf("agent environment lacks %s", want)
		}
	}
	if want := []string{"TOKEN=s3cr3t"}; !slices.Equal(f.runner.cfg.HarnessProfiles["h"].Env, want) {
		t.Errorf("the run changed the shared profile: %q", f.runner.cfg.HarnessProfiles["h"].Env)
	}
}

func TestRemoteTurns(t *testing.T) {
	t.Setenv("DAEMON_ONLY", "canary")
	eachRemoteDriver(t, func(t *testing.T, f *remoteFixture) {
		t.Helper()
		touch(t, f.dir+"/linger")
		res := f.mustTurn(t, 1)
		if !strings.HasSuffix(res.ThreadHarness, "@box") {
			t.Errorf("thread origin = %q", res.ThreadHarness)
		}
		f.mustTurn(t, 2)
		pids := agentPIDs(t, f.dir)
		if len(pids) != 1 {
			t.Fatalf("agents started = %v, want one for both turns", pids)
		}
		clients := f.srv.Clients(t)
		if len(f.pgids) != 1 || f.pgids[0] != clients[len(clients)-1].PID {
			t.Errorf("persisted %v, want the local ssh client %d", f.pgids, clients[len(clients)-1].PID)
		}
		env := "\n" + readFile(f.dir+"/env")
		for _, want := range []string{"TOKEN=s3cr3t", "GIT_AUTHOR_NAME=Bot", "LAMBE_DEPTH=1"} {
			if !strings.Contains(env, "\n"+want+"\n") {
				t.Errorf("agent environment lacks %s", want)
			}
		}
		if strings.Contains(env, "canary") {
			t.Error("daemon environment forwarded")
		}
		received := readFile(f.dir + "/received")
		if strings.Contains(received, `"cwd"`) && !strings.Contains(received, `"cwd":"`+f.dir+`"`) {
			t.Errorf("protocol cwd is not the remote workspace: %s", received)
		}
		if strings.Contains(received, `writableRoots`) && !strings.Contains(received, `"writableRoots":["`+f.dir+`"]`) {
			t.Errorf("sandbox root is not the remote workspace: %s", received)
		}
		for _, c := range clients {
			if strings.Contains(strings.Join(c.Argv, " "), "s3cr3t") {
				t.Fatal("secret in a client's argv")
			}
		}
		f.runner.CloseSession(t.Context(), "issue")
		expectGone(t, pids[0])
	})
}

func TestRemoteFailuresBeforeThePrompt(t *testing.T) {
	eachRemoteDriver(t, func(t *testing.T, f *remoteFixture) {
		t.Helper()
		tests := []struct {
			name        string
			arrange     func()
			unreachable bool
		}{
			{"host down", func() { f.srv.SetDown(t, true) }, true},
			// Connection 1 prepares the launch and 2 carries the agent.
			{"launch cannot connect", func() { f.srv.FailNext(t, 2) }, true},
			{"agent itself exits 255", func() { touch(t, f.dir+"/die") }, false},
		}
		for _, tt := range tests {
			tt.arrange()
			res, err := f.turn(t.Context(), 1, "work")
			if err == nil || res.Exit != symphony.TurnFailure || errors.Is(err, remote.ErrUnreachable) != tt.unreachable {
				t.Errorf("%s: %+v, %v", tt.name, res, err)
			}
			if tt.name == "host down" {
				f.srv.SetDown(t, false)
			}
		}
		if strings.Contains(readFile(f.dir+"/received"), "work") {
			t.Fatal("a failed launch was prompted")
		}
		f.mustTurn(t, 1)
	})
}

func TestRemoteConnectionLoss(t *testing.T) {
	eachRemoteDriver(t, func(t *testing.T, f *remoteFixture) {
		t.Helper()
		touch(t, f.dir+"/linger")
		drop := func() {
			// A real client exits 255 on a lost connection and on SIGTERM.
			pgid := f.pgids[len(f.pgids)-1]
			if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			sshtest.Eventually(t, "client exit", func() bool { return !proc.GroupAlive(pgid) })
		}

		// Mid-turn, the prompt may have had effects: an ordinary failure.
		type outcome struct {
			res symphony.TurnResult
			err error
		}
		result := make(chan outcome, 1)
		go func() {
			res, err := f.turn(t.Context(), 1, "please hang")
			result <- outcome{res, err}
		}()
		sshtest.Eventually(t, "prompt", func() bool { return readFile(f.dir+"/hanging") != "" })
		drop()
		out := <-result
		if out.err == nil || out.res.Exit != symphony.TurnFailure || errors.Is(out.err, remote.ErrUnreachable) {
			t.Fatalf("dropped turn = %+v, %v", out.res, out.err)
		}
		expectGone(t, agentPIDs(t, f.dir)[0])

		// Between turns, the agent is replaced before the next prompt.
		f.mustTurn(t, 1)
		drop()
		f.mustTurn(t, 2)
		pids := agentPIDs(t, f.dir)
		if len(pids) != 3 {
			t.Fatalf("agents started = %v, want three", pids)
		}
		expectGone(t, pids[1])

		drop()
		f.srv.SetDown(t, true)
		if _, err := f.turn(t.Context(), 3, "work"); !errors.Is(err, remote.ErrUnreachable) {
			t.Fatalf("turn on a lost host = %v", err)
		}
		f.srv.SetDown(t, false)
		if h, err := f.runner.hosts("box"); err != nil || h.StopAgent(t.Context(), "issue") != nil {
			t.Fatal("cannot stop the orphan once the host is back")
		}
		expectGone(t, pids[2])
	})
}

func TestCanceledRemoteTurnStopsTheAgent(t *testing.T) {
	eachRemoteDriver(t, func(t *testing.T, f *remoteFixture) {
		t.Helper()
		for i, offline := range []bool{false, true} {
			touch(t, f.dir+"/linger")
			_ = os.Remove(f.dir + "/hanging")
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() {
				_, err := f.turn(ctx, 1, "please hang")
				result <- err
			}()
			sshtest.Eventually(t, "prompt", func() bool { return readFile(f.dir+"/hanging") != "" })
			if offline {
				f.srv.SetDown(t, true)
			}
			started := time.Now()
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled turn = %v", err)
			}
			if took := time.Since(started); took > driverCloseBound {
				t.Fatalf("cancel took %s", took)
			}
			if offline {
				f.srv.SetDown(t, false)
				if h, err := f.runner.hosts("box"); err != nil || h.StopAgent(t.Context(), "issue") != nil {
					t.Fatal("cannot stop the orphan once the host is back")
				}
			}
			expectGone(t, agentPIDs(t, f.dir)[i])
		}
	})
}

func TestDriversAndThreadsStayOnTheirHost(t *testing.T) {
	f := newRemoteFixture(t, "acp")
	touch(t, f.dir+"/linger")
	first := f.mustTurn(t, 1)
	other := f.workspace(t, "other")
	req := symphony.TurnRequest{
		SessionID: "issue", Attempt: 1, Turn: 2, Prompt: "work", Host: "other", Workspace: other,
		ThreadID: first.ThreadID, ThreadHarness: first.ThreadHarness,
	}
	if _, err := f.runner.RunTurn(t.Context(), req); !errors.Is(err, symphony.ErrRestartFromFullPrompt) {
		t.Fatalf("continuation on another host = %v", err)
	}
	req.Turn = 1
	res, err := f.runner.RunTurn(t.Context(), req)
	if err != nil || !res.Settled || !strings.HasSuffix(res.ThreadHarness, "@other") {
		t.Fatalf("moved turn = %+v, %v", res, err)
	}
	expectGone(t, agentPIDs(t, f.dir)[0])
	moved := agentPIDs(t, other)
	if len(moved) != 1 {
		t.Fatalf("agents on the new host = %v", moved)
	}

	// The agent does not exist here, so only a reused driver could succeed.
	req.Host, req.Workspace = symphony.LocalHost, t.TempDir()
	if res, err := f.runner.RunTurn(t.Context(), req); err == nil {
		t.Fatalf("local turn used a remote driver: %+v", res)
	}
	expectGone(t, moved[0])

	f.runner.hosts = nil
	req.Host = "box"
	if _, err := f.runner.RunTurn(t.Context(), req); err == nil {
		t.Fatal("remote turn ran without worker hosts")
	}
}

func TestSymphonyProfileRunsRemotely(t *testing.T) {
	f := newRemoteFixture(t, "codex-app-server")
	f.runner.workflow = func() *symphony.Workflow {
		return &symphony.Workflow{CodexCommand: "exec remote-agent", TrackerSecretEnv: []string{"TOKEN"}, CodexReadTimeout: time.Second}
	}
	f.mustTurn(t, 1)
	if env := readFile(f.dir + "/env"); strings.Contains(env, "s3cr3t") || !strings.Contains(env, "LAMBE_DEPTH=1") {
		t.Fatalf("environment = %s", env)
	}
}

func TestRemoteGates(t *testing.T) {
	f := newRemoteFixture(t, "pi")
	asm := &Assembly{Gates: &gate.Runner{}}
	useWorkerHosts(asm, f.runner.hosts)
	exec, err := asm.Gates.(*gate.Runner).Remote("box")
	if err != nil {
		t.Fatal(err)
	}
	run := func(command string, timeout time.Duration) (string, error) {
		return exec(t.Context(), f.dir, command, []string{"LAMBE_ISSUE_ID=it's 1"}, timeout)
	}
	if out, err := run(`pwd -P; echo "$LAMBE_ISSUE_ID"`, time.Minute); err != nil || out != f.dir+"\nit's 1" {
		t.Errorf("green = %q, %v", out, err)
	}
	var red *gate.ExitFailure
	if _, err := run("echo broken; exit 255", time.Minute); !errors.As(err, &red) || red.Code != 255 || red.Output != "broken" {
		t.Errorf("red = %v", err)
	}
	if _, err := run("sleep 30", 300*time.Millisecond); !errors.Is(err, worker.ErrTimeout) || errors.As(err, &red) || errors.Is(err, remote.ErrUnreachable) {
		t.Errorf("timeout = %v", err)
	}
	f.srv.SetDown(t, true)
	if _, err := run("true", time.Minute); !errors.Is(err, remote.ErrUnreachable) {
		t.Errorf("unreachable = %v", err)
	}
}
