package hostqueue

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/remote"
)

// transportFunc is a remote.Transport backed by a function.
type transportFunc func(ctx context.Context, cmd remote.Command) (remote.Result, error)

func (f transportFunc) Run(ctx context.Context, cmd remote.Command) (remote.Result, error) {
	return f(ctx, cmd)
}

// dialTo returns a Dialer that hands every host the same transport.
func dialTo(f transportFunc) Dialer {
	return func(config.Host, time.Duration) (remote.Transport, error) { return f, nil }
}

// reply answers a query the way the scripts do: noise, the marker, output.
func reply(cmd remote.Command, code int, stdout, stderr string) remote.Result {
	marker := cmd.Args[1]
	return remote.Result{
		Stdout:   []byte("motd [1,2]\n" + marker + "\n" + stdout),
		Stderr:   []byte("banner\n" + marker + "\n" + stderr),
		ExitCode: code,
	}
}

func testHost(name string, kind remote.Kind) config.Host {
	return config.Host{Name: name, Transport: kind, Target: name + ".example", Lambe: "lambe"}
}

func TestQueryDecodesAndClassifies(t *testing.T) {
	output := func(code int, stdout, stderr string) transportFunc {
		return func(_ context.Context, cmd remote.Command) (remote.Result, error) {
			return reply(cmd, code, stdout, stderr), nil
		}
	}
	raw := func(res remote.Result, err error) transportFunc {
		return func(context.Context, remote.Command) (remote.Result, error) { return res, err }
	}
	const healthy = `{"state_dir":"/s","instance":"lambe","rows":[{"id":"T-1","blocked":false}]`
	tests := []struct {
		name string
		kind remote.Kind
		run  transportFunc
		want ErrorKind // empty means one healthy queue
		text string
	}{
		{name: "healthy", run: output(0, "["+healthy+"}]\n", "")},
		{name: "unknown fields and a forged host", run: output(0, "["+healthy+`,"host":"evil","error_kind":"offline","future":{"x":[1]}}]`, "")},
		{name: "trailing noise", run: output(0, "["+healthy+"}]\nlogout\n", "")},
		{name: "ssh offline", run: raw(remote.Result{}, fmt.Errorf("ssh box: %w: refused", remote.ErrUnreachable)), want: KindOffline, text: "box.example true`: refused"},
		{name: "rex offline", kind: remote.KindRex, run: raw(remote.Result{}, fmt.Errorf("rex box: %w: refused", remote.ErrUnreachable)), want: KindOffline, text: "rex -S box.example whoami"},
		{name: "client missing here", run: raw(remote.Result{}, fmt.Errorf("ssh box: %w", &exec.Error{Name: "ssh", Err: exec.ErrNotFound})), want: KindFailed, text: "ssh client is not installed"},
		{name: "other transport error", run: raw(remote.Result{}, errors.New("odd")), want: KindFailed, text: "odd"},
		{name: "oversized", run: raw(remote.Result{}, fmt.Errorf("ssh box: %w", remote.ErrOutputTooLarge)), want: KindIncompatible, text: "8 MiB"},
		{name: "not found", run: output(127, "", "sh: lambe: not found"), want: KindLambeMissing, text: `cannot run "lambe"`},
		{name: "not executable", run: output(126, "", ""), want: KindLambeMissing, text: "full path"},
		{name: "older lambe", run: output(2, "", "lambe: unknown command \"global\"\nrun 'lambe help'"), want: KindIncompatible, text: `upgrade lambe there: lambe: unknown command "global"`},
		{name: "remote failure", run: output(1, "", strings.Repeat("é", 5000)), want: KindFailed, text: "(exit 1): éé"},
		{name: "remote failure without text", run: output(1, "", ""), want: KindFailed, text: "no error text"},
		{name: "profile exits with an error", run: raw(remote.Result{ExitCode: 3, Stderr: []byte("bad profile")}, nil), want: KindFailed, text: "login shell failed before lambe started (exit 3)"},
		{name: "profile exits cleanly", run: raw(remote.Result{Stdout: []byte("[]")}, nil), want: KindFailed, text: "login shell ended"},
		{name: "not JSON", run: output(0, "hello", ""), want: KindIncompatible, text: "compare lambe versions"},
		{name: "empty output", run: output(0, "", ""), want: KindIncompatible},
		{name: "truncated", run: output(0, "["+healthy, ""), want: KindIncompatible},
		{name: "null", run: output(0, "null", ""), want: KindIncompatible, text: "got null"},
		{name: "object", run: output(0, healthy+"}", ""), want: KindIncompatible},
		{name: "wrong elements", run: output(0, "[null]", ""), want: KindIncompatible, text: "no state_dir"},
		{name: "wrong field type", run: output(0, `[{"state_dir":"/s","rows":{}}]`, ""), want: KindIncompatible},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.kind == "" {
				tt.kind = remote.KindSSH
			}
			got := Client{Dial: dialTo(tt.run)}.Query(t.Context(), []config.Host{testHost("box", tt.kind)})
			if len(got) != 1 {
				t.Fatalf("queues = %+v", got)
			}
			q := got[0]
			if q.Host != "box" || q.ErrorKind != tt.want || q.Rows == nil || !strings.Contains(q.Error, tt.text) {
				t.Fatalf("queue = %+v", q)
			}
			if healthy := tt.want == ""; healthy != (q.Error == "") || healthy != (len(q.Rows) == 1) {
				t.Fatalf("queue = %+v", q)
			}
			if n := len([]rune(q.Error)); n > maxDetailRunes+200 {
				t.Fatalf("error text has %d runes", n)
			}
		})
	}
}

func TestQueryReportsDialFailure(t *testing.T) {
	got := Client{}.Query(t.Context(), []config.Host{{Name: "box", Transport: "telnet", Target: "box"}})
	if len(got) != 1 || got[0].ErrorKind != KindFailed || !strings.Contains(got[0].Error, "telnet") {
		t.Fatalf("queues = %+v", got)
	}
}

func TestQueryPassesOnlyLocalFlags(t *testing.T) {
	host := testHost("box", remote.KindSSH)
	host.Lambe = "/opt/my lambe"
	host.StateDirs = []string{"~/a b", "/x;id"}
	var args []string
	Client{Dial: dialTo(func(_ context.Context, cmd remote.Command) (remote.Result, error) {
		args = cmd.Args[2:]
		if strings.Contains(cmd.Script+cmd.Args[0], "my lambe") || strings.Contains(cmd.Script+cmd.Args[0], ";id") {
			t.Error("configuration was interpolated into a script")
		}
		return reply(cmd, 0, "[]", ""), nil
	})}.Query(t.Context(), []config.Host{host})
	want := []string{"/opt/my lambe", "global", "--json", "--state-dir", "~/a b", "--state-dir", "/x;id"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %q", args)
	}
}

// Every query waits for all the others to start, so a sequential
// implementation times out. One host never answers at all.
func TestQueryRunsHostsTogetherAndKeepsOrder(t *testing.T) {
	names := []string{"d", "stuck", "b", "a", "c"}
	hosts := make([]config.Host, len(names))
	for i, name := range names {
		hosts[i] = testHost(name, remote.KindSSH)
	}
	var started atomic.Int32
	all := make(chan struct{})
	dial := func(host config.Host, connect time.Duration) (remote.Transport, error) {
		if connect != 250*time.Millisecond {
			t.Errorf("connect timeout = %s", connect)
		}
		return transportFunc(func(ctx context.Context, cmd remote.Command) (remote.Result, error) {
			if int(started.Add(1)) == len(names) {
				close(all)
			}
			select {
			case <-all:
			case <-ctx.Done():
				return remote.Result{}, ctx.Err()
			}
			if host.Name == "stuck" {
				<-ctx.Done()
				return remote.Result{}, fmt.Errorf("ssh stuck: %w", ctx.Err())
			}
			return reply(cmd, 0, `[{"state_dir":"/1","rows":null},{"state_dir":"/2","rows":null}]`, ""), nil
		}), nil
	}
	got := Client{Timeout: 500 * time.Millisecond, Dial: dial}.Query(t.Context(), hosts)
	var order []string
	for _, q := range got {
		order = append(order, q.Host+q.StateDir+string(q.ErrorKind))
	}
	if want := []string{"d/1", "d/2", "stucktimeout", "b/1", "b/2", "a/1", "a/2", "c/1", "c/2"}; !slices.Equal(order, want) {
		t.Fatalf("order = %q", order)
	}
}

// Rex cleans up after its deadline; that must not hold the caller.
func TestQueryAbandonsTransportThatOverrunsItsDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	start := time.Now()
	got := Client{Timeout: 50 * time.Millisecond, Dial: dialTo(func(context.Context, remote.Command) (remote.Result, error) {
		<-release
		return remote.Result{}, nil
	})}.Query(t.Context(), []config.Host{testHost("box", remote.KindRex)})
	if len(got) != 1 || got[0].ErrorKind != KindTimeout || !strings.Contains(got[0].Error, "50ms") {
		t.Fatalf("queues = %+v", got)
	}
	if took := time.Since(start); took > remote.AbandonGrace+5*time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestBoundedMatchesReference(t *testing.T) {
	reference := func(text string) string {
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
	cases := []string{
		"",
		"   \t\n\u00a0  ",
		"  hello\tworld\n\nagain  ",
		"\xff\xfe  \x80\x81",
		"\xff\u00a0\xfe",
		strings.Repeat("a", maxDetailRunes),
		strings.Repeat("a", maxDetailRunes) + "   ",
		strings.Repeat("a", maxDetailRunes) + " b",
		strings.Repeat("a", maxDetailRunes-1) + " b",
		strings.Repeat("a", maxDetailRunes-2) + " b",
		strings.Repeat("é", maxDetailRunes+25),
		strings.Repeat("x\xff", maxDetailRunes),
		// Past the 16*maxDetailRunes byte cut: the rune cap hits first.
		strings.Repeat("a", 16*maxDetailRunes+10),
		strings.Repeat("é", 3000),
		strings.Repeat("word ", 2000),
		strings.Repeat("\xff", 16*maxDetailRunes+10),
	}
	for _, tc := range cases {
		if got, want := bounded(tc), reference(tc); got != want {
			t.Errorf("bounded(%q) = %q, want %q", tc, got, want)
		}
	}
}

func TestBoundedByteCutMidRuneAndInvalidRun(t *testing.T) {
	// The byte cut lands inside a 2-byte rune: the lone lead byte must
	// collapse to a single '?' rather than vanish or duplicate.
	if got := bounded(strings.Repeat(" ", 16*maxDetailRunes-1) + "\xc3\xa9" + " x"); got != "?" {
		t.Errorf("mid-rune cut = %q, want %q", got, "?")
	}
	// A run of invalid bytes straddling the cut collapses to one '?'.
	if got := bounded(strings.Repeat(" ", 16*maxDetailRunes-2) + "\xff\xff\xff" + "hello"); got != "?" {
		t.Errorf("invalid run at cut = %q, want %q", got, "?")
	}
	// A valid rune just past the cut is dropped entirely.
	if got := bounded(strings.Repeat(" ", 16*maxDetailRunes) + "hello"); got != "" {
		t.Errorf("past cut = %q, want empty", got)
	}
}
