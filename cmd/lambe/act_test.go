//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/stateapi"
	"github.com/andrew-bierman/lambe/internal/worker/sshtest"
)

// actHost is a fake ssh host whose lambe is this script body. The script sees
// its arguments one per line in $HOME/args.
func actHost(t *testing.T, script string) *sshtest.Server {
	t.Helper()
	useHosts(t, "hosts:\n  - {name: mini, transport: ssh, lambe: ~/lambe, state_dirs: [~/state]}\n")
	server := sshtest.Install(t, "")
	body := "#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done >\"$HOME/args\"\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(server.Home, "lambe"), []byte(body), 0o700); err != nil { //nolint:gosec // G306: test executable
		t.Fatal(err)
	}
	return server
}

func act(args ...string) (string, error) {
	var out bytes.Buffer
	err := runAct(args, &out, hostqueue.Dial)
	return out.String(), err
}

func actRefusal(t *testing.T, out string, err error) httpstate.ActionError {
	t.Helper()
	var got httpstate.ActionError
	if !errors.Is(err, errActFailed) || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("err = %v, out = %s", err, out)
	}
	return got
}

const appliedStop = `printf '%s\n' '{"schema":"abacus.action.v1","action":"stop","issue":"p-1","dry_run":false,"applied":true,"state_after":"needs-human","extra":1}'`

func TestActForwardsToHostThroughNoisyProfile(t *testing.T) {
	server := actHost(t, appliedStop)
	if err := os.WriteFile(filepath.Join(server.Home, ".profile"), []byte("echo welcome; echo warning >&2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const hostile = `$(touch pwned); 'q' "d" ` + "`id`" + ` \ & ~/x`
	out, err := act("stop", "p-1", "--host", "mini", "--reason", hostile, "--via", "~/via", "--store", "web", "--apply", "--idempotency-key", "k-1", "--expect-state", "in_progress", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got httpstate.ActionResponse
	if err := json.Unmarshal([]byte(out), &got); err != nil || !got.Applied || got.StateAfter != "needs-human" {
		t.Fatalf("out = %s, %v", out, err)
	}
	args, err := os.ReadFile(filepath.Join(server.Home, "args"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"act", "stop", "p-1", "--json", "--state-dir", filepath.Join(server.Home, "state"),
		"--reason=" + hostile, "--store=web", "--expect-state=in_progress", "--via=~/via",
		"--apply", "--idempotency-key=k-1", "--timeout=2m0s",
	}, "\n") + "\n"
	if string(args) != want {
		t.Fatalf("remote args =\n%s\nwant\n%s", args, want)
	}
	if _, err := os.Stat(filepath.Join(server.Home, "pwned")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an argument ran as shell text: %v", err)
	}
}

func TestActHostFailures(t *testing.T) {
	apply := []string{"stop", "p-1", "--host", "mini", "--apply", "--idempotency-key", "k", "--json"}
	for name, tc := range map[string]struct {
		script, code, outcome string
		args                  []string
		down                  bool
	}{
		"timeout":        {script: "sleep 30", code: httpstate.CodeHostTimeout, outcome: "unknown", args: []string{"--timeout", "2s"}},
		"old lambe":      {script: `echo 'lambe: unknown command "act"' >&2; exit 2`, code: httpstate.CodeIncompatible, outcome: "not_applied"},
		"missing lambe":  {script: "exit 127", code: httpstate.CodeLambeMissing, outcome: "not_applied"},
		"offline":        {script: "exit 0", code: httpstate.CodeHostOffline, outcome: "unknown", down: true},
		"garbage":        {script: "echo nonsense", code: httpstate.CodeIncompatible, outcome: "unknown"},
		"wrong answer":   {script: strings.ReplaceAll(appliedStop, "p-1", "p-2"), code: httpstate.CodeIncompatible, outcome: "unknown"},
		"remote refusal": {script: `echo '{"schema":"abacus.action.v1","error":"not_owner","message":"held","outcome":"not_applied"}'; exit 1`, code: httpstate.CodeNotOwner, outcome: "not_applied"},
	} {
		t.Run(name, func(t *testing.T) {
			server := actHost(t, tc.script)
			if tc.down {
				server.SetDown(t, true)
			}
			out, err := act(append(append([]string(nil), apply...), tc.args...)...)
			if got := actRefusal(t, out, err); got.Code != tc.code || got.Outcome != tc.outcome {
				t.Fatalf("got %+v, want %s %s", got, tc.code, tc.outcome)
			}
		})
	}
}

type cliActions struct{ httpstate.StateSource }

func (cliActions) Act(_ context.Context, req httpstate.ActionRequest, key string) (httpstate.ActionResponse, error) {
	if req.Issue == "parked" {
		return httpstate.ActionResponse{}, httpstate.NewActionError(httpstate.CodeNotStoppable, "nothing to stop")
	}
	return httpstate.ActionResponse{Schema: httpstate.ActionSchema, Action: req.Action, Issue: req.Issue, Store: req.Store, Applied: req.Apply(), ReceiptID: key, Effects: []string{"park"}}, nil
}

// serveActions publishes a descriptor for a state API that takes actions.
func serveActions(t *testing.T, stateDir, instance string) {
	t.Helper()
	describeDaemon(t, stateDir, instance, "", listenActions(t))
}

// listenActions serves a state API that takes actions and returns its address.
func listenActions(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httpstate.New(cliActions{}, ln)
	srv := httptest.NewUnstartedServer(httpstate.BearerAuth("secret", "127.0.0.1")(server.Handler()))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return ln.Addr().String()
}

func describeDaemon(t *testing.T, stateDir, instance, store, addr string) {
	t.Helper()
	body, err := json.Marshal(stateapi.Descriptor{SchemaVersion: 1, Instance: instance, Store: store, Addr: addr, BearerToken: "secret"}) //nolint:gosec // G117: fixture token
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateapi.LiveDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateapi.LiveDir(stateDir), "stateapi-"+instance+".json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestActLocal(t *testing.T) {
	useHosts(t, "")
	dir := t.TempDir()
	out, err := act("retry", "p-1", "--state-dir", dir, "--json")
	if got := actRefusal(t, out, err); got.Code != httpstate.CodeDaemonUnavailable || got.Outcome != "not_applied" {
		t.Fatalf("no daemon: %+v", got)
	}
	serveActions(t, dir, "lambe-a")
	out, err = act("stop", "p-1", "--state-dir", dir, "--apply", "--idempotency-key", "k")
	if err != nil || !strings.Contains(out, "Applied (receipt k)") {
		t.Fatalf("apply = %q, %v", out, err)
	}
	out, err = act("stop", "parked", "--state-dir", dir, "--json")
	if got := actRefusal(t, out, err); got.Code != httpstate.CodeNotStoppable {
		t.Fatalf("refusal: %+v", got)
	}
	serveActions(t, dir, "lambe-b")
	out, err = act("retry", "p-1", "--state-dir", dir, "--json")
	if got := actRefusal(t, out, err); got.Code != httpstate.CodeBadRequest || !strings.Contains(got.Message, "lambe-a, lambe-b") {
		t.Fatalf("two daemons: %+v", got)
	}
	if _, err := act("retry", "p-1", "--state-dir", dir, "--instance", "lambe-b"); err != nil {
		t.Fatal(err)
	}
}

// The stores of one multiplexed daemon are one daemon to act on. Without a
// choice it is asked to find the task; an instance's token is a choice.
func TestActLocalMultiplexed(t *testing.T) {
	useHosts(t, "")
	dir := t.TempDir()
	addr := listenActions(t)
	describeDaemon(t, dir, "lambe-a", "api", addr)
	describeDaemon(t, dir, "lambe-b", "web", addr)
	sent := func(args ...string) string {
		t.Helper()
		out, err := act(append([]string{"retry", "p-1", "--state-dir", dir, "--json"}, args...)...)
		var got httpstate.ActionResponse
		if err != nil || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("act %v = %s, %v", args, out, err)
		}
		return got.Store
	}
	for want, args := range map[string][]string{
		httpstate.AnyStore: nil,
		"web":              {"--store", "web"},
		"down":             {"--store", "down"}, // has no endpoint; the daemon refuses
		"":                 {"--instance", "lambe-b"},
	} {
		if got := sent(args...); got != want {
			t.Errorf("act %v asked for store %q, want %q", args, got, want)
		}
	}
	out, err := act("retry", "p-1", "--state-dir", dir, "--store", "web")
	if err != nil || !strings.Contains(out, "retry p-1 in web on") {
		t.Errorf("text = %q, %v", out, err)
	}

	serveActions(t, dir, "lambe-c")
	out, err = act("retry", "p-1", "--state-dir", dir, "--json")
	if got := actRefusal(t, out, err); got.Code != httpstate.CodeBadRequest {
		t.Errorf("two daemons: %+v", got)
	}
	if got := sent("--store", "api"); got != "api" {
		t.Errorf("a store only one daemon has: asked for %q", got)
	}
}

func TestActUsage(t *testing.T) {
	useHosts(t, "")
	for _, args := range [][]string{
		{"retry"},
		{"pause", "p-1"},
		{"add", "p-1"},
		{"retry", "p-1", "--apply"},
		{"retry", "p-1", "--idempotency-key", "k"},
		{"retry", "p-1", "--reason", "x"},
		{"retry", "~root"},
		{"retry", "p-1", "--store", "a", "--instance", "b"},
		{"stop", "p-1", "--reason", "two\nlines"},
		{"retry", "p-1", "--host", "nowhere"},
	} {
		var usage usageError
		if _, err := act(args...); !errors.As(err, &usage) {
			t.Errorf("act %v = %v, want a usage error", args, err)
		}
	}
}

// A server error that is not an action error proves nothing about the write.
func TestActServerErrorIsUnknown(t *testing.T) {
	useHosts(t, "")
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	describeDaemon(t, dir, "lambe-a", "", ln.Addr().String())
	out, err := act("stop", "p-1", "--state-dir", dir, "--apply", "--idempotency-key", "k", "--json")
	if got := actRefusal(t, out, err); got.Code != httpstate.CodeUnknownOutcome || got.Outcome != httpstate.OutcomeUnknown {
		t.Fatalf("got %+v", got)
	}
}
