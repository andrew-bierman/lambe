package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// gateFakeGh answers for pull request 17: its checks run, fail, and pass on
// the third look. Every answer comes with a warning on stderr.
const gateFakeGh = `#!/bin/sh
echo 'mise WARN a newer gh is available' >&2
case "$1 $2" in
"pr view") echo '{"headRefOid":"0123456789012345678901234567890123456abc"}' ;;
"run list")
	echo look >>"$LAMBE_FAKE_DIR/looks"
	case $(wc -l <"$LAMBE_FAKE_DIR/looks") in
	*1) echo '[{"status":"in_progress","conclusion":""}]' ;;
	*2) echo '[{"status":"completed","conclusion":"failure"}]' ;;
	*) echo '[{"status":"completed","conclusion":"success"}]' ;;
	esac ;;
*) exit 2 ;;
esac
`

// A task gated on CI: pending checks reuse the finished turn, failed checks
// cost one more agent turn, and only passing checks close the task. The
// daemon registers its needs-human status without dropping the project's own.
func TestE2EGateClosesOnlyOnPassingChecks(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	rig := newSupervisionRig(t, "exit 1")
	for i, kv := range rig.env {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			rig.env[i] = "PATH=" + bin + string(os.PathListSeparator) + path
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gateFakeGh), 0o700); err != nil { //nolint:gosec // G306: the fake gh must be executable.
		t.Fatal(err)
	}
	rig.write(filepath.Join(rig.repo, ".beads", "formulas", "done.formula.toml"), "[gate]\ntype = \"gh:run\"\npr = \"17\"\n")
	cmd := exec.Command("bd", "config", "set", "status.custom", "in_review") // #nosec G204 -- fixed test arguments
	cmd.Dir, cmd.Env = rig.repo, rig.env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bd config set: %v: %s", err, out)
	}

	daemonCmd := rig.start("only")
	rig.waitClosed(480 * time.Second)
	stopDaemon(t, daemonCmd)
	looks, err := os.ReadFile(filepath.Join(rig.root, "fake", "looks"))
	if err != nil {
		t.Fatal(err)
	}
	if turns, _ := rig.spawns(); len(turns) != 2 || strings.Count(string(looks), "\n") != 3 {
		t.Fatalf("%d agent turns and %d looks at CI, want 2 and 3\n%s", len(turns), strings.Count(string(looks), "\n"), rig.logText())
	}
	got, err := tracker.NewShellTransport("bd", rig.repo, "lambe@e2e").ConfigGet(t.Context(), "status.custom")
	if err != nil || got != "in_review,needs-human" {
		t.Fatalf("custom statuses = %q, %v; want the project's own kept", got, err)
	}
}

// One lambe mcp process gets a bad line, a large call, and concurrent calls,
// then loses its client while a spawn is in flight.
func TestE2EMCPStdioSession(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, "exit 1")
	cmd := exec.Command(lambeBin, "mcp", "-config", rig.cfg) // #nosec G204 -- binary built by this test
	cmd.Dir, cmd.Env = rig.root, rig.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	watchdog := time.AfterFunc(3*time.Minute, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			t.Fatalf("server gone: %v", err)
		}
	}
	type reply struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	out := bufio.NewReader(stdout)
	receive := func() (r reply) {
		t.Helper()
		line, err := out.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatalf("reply is not one JSON line: %v: %.200s", err, line)
		}
		return r
	}
	call := func(id int, tool, args string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, tool, args)
	}

	send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`)
	receive()
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","method":"notifications/unheard-of"}`)
	send(`{"jsonrpc":`)
	if r := receive(); r.Error == nil || r.Error.Code != -32700 {
		t.Fatalf("malformed line answered %+v, want a parse error", r)
	}
	send(call(1, "lambe_status", `{"handle":"`+strings.Repeat("x", 4<<20)+`"}`))
	if r := receive(); string(r.ID) != "1" || !r.Result.IsError {
		t.Fatalf("large unknown handle: id %s, want a tool error for 1", r.ID)
	}
	const calls = 20
	for i := range calls {
		send(call(100+i, "lambe_list", `{}`))
	}
	seen := map[string]bool{}
	for range calls {
		r := receive()
		if r.Error != nil || r.Result.IsError {
			t.Fatalf("concurrent call failed: %+v", r)
		}
		seen[string(r.ID)] = true
	}
	if len(seen) != calls {
		t.Fatalf("%d distinct replies, want %d", len(seen), calls)
	}

	send(call(2, "lambe_spawn", `{"issue_id":"cut-off","prompt":"p"}`))
	_ = stdin.Close()
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("lambe mcp after its client left: %v\n%s", err, stderr.String())
	}
	// The interrupted tracker write must not leave the tracker unusable.
	rig.addIssue("after", "still writable")
}
