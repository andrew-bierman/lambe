package tracker_test

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// symphonyFixture returns a reader over an adapter that consumes its request
// and then runs body from a directory holding the given reply file.
func symphonyFixture(t *testing.T, body, reply string) (reader *tracker.SymphonyCommand, dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "reply"), []byte(reply), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nIFS= read -r request\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "adapter"), []byte(script), 0o700); err != nil { // #nosec G306 -- private, directly invoked test fixture
		t.Fatal(err)
	}
	reader, err := tracker.NewSymphonyCommand([]string{"./adapter"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	return reader, dir
}

// symphonyRow renders a complete issue row with one field replaced. An empty
// value removes the field.
func symphonyRow(id, field, value string) string {
	row := map[string]json.RawMessage{
		"id": json.RawMessage(strconv.Quote(id)), "identifier": json.RawMessage(strconv.Quote("KEY-" + id)),
		"title": json.RawMessage(`"Work"`), "state": json.RawMessage(`"Todo"`), "dispatchable": json.RawMessage(`true`),
		"native_ref": json.RawMessage(`{"ticket":"T-1"}`), "description": json.RawMessage(`"text"`),
		"priority": json.RawMessage(`3`), "branch_name": json.RawMessage(`"topic"`), "url": json.RawMessage(`"https://example.test/1"`),
		"assignee_id": json.RawMessage(`"user"`), "labels": json.RawMessage(`["backend"]`),
		"blocked_by": json.RawMessage(`[{"id":"dep"}]`),
		"created_at": json.RawMessage(`"2026-01-13T01:02:03Z"`), "updated_at": json.RawMessage(`"2026-01-13T01:02:03Z"`),
	}
	if value == "" {
		delete(row, field)
	} else if field != "" {
		row[field] = json.RawMessage(value)
	}
	data, err := json.Marshal(row)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func symphonyReply(rows ...string) string {
	return `{"version":1,"result":[` + strings.Join(rows, ",") + `]}`
}

func issueIDs(issues []tracker.SymphonyIssue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func wantCategory(t *testing.T, got []tracker.SymphonyIssue, err error, category string) {
	t.Helper()
	var adapterErr *tracker.AdapterError
	if got != nil || !errors.As(err, &adapterErr) || adapterErr.Category != category {
		t.Errorf("read = %+v, %v; want no issues and category %s", got, err, category)
	}
}

// captureLogs redirects the default logger. Callers must not be parallel.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// §17.3: state-list reads log omitted malformed required records; ID refresh
// fails malformed requested records instead of treating them as invisible.
func TestSymphony173MalformedRequiredFields(t *testing.T) {
	for _, tc := range []struct{ name, field, value string }{
		{"id missing", "id", ""},
		{"id number", "id", "7"},
		{"id blank", "id", `" "`},
		{"identifier null", "identifier", "null"},
		{"identifier blank", "identifier", `""`},
		{"title missing", "title", ""},
		{"title object", "title", "{}"},
		{"state null", "state", "null"},
		{"state blank", "state", `"\t"`},
		{"dispatchable missing", "dispatchable", ""},
		{"dispatchable null", "dispatchable", "null"},
		{"dispatchable string", "dispatchable", `"true"`},
		{"dispatchable number", "dispatchable", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			reader, _ := symphonyFixture(t, "cat reply", symphonyReply(
				symphonyRow("z", "", "-"), symphonyRow("bad", tc.field, tc.value), symphonyRow("a", "", "-")))
			got, err := reader.FetchIssuesByStates(t.Context(), []string{"Todo"})
			if err != nil || !slices.Equal(issueIDs(got), []string{"z", "a"}) {
				t.Errorf("state list = %v, %v; want the valid neighbors in order", issueIDs(got), err)
			}
			if text := logs.String(); strings.Count(text, "omitted malformed issue") != 1 || !strings.Contains(text, `"row":1`) {
				t.Errorf("omission log = %q, want one entry for row 1", text)
			}
			got, err = reader.FetchIssuesByIDs(t.Context(), []string{"z", "bad", "a"})
			wantCategory(t, got, err, "tracker_response")
		})
	}
}

// §17.3: unusable optional provider metadata normalizes to null/empty without
// hiding valid required fields.
func TestSymphony173UnusableOptionalMetadata(t *testing.T) {
	t.Parallel()
	absent := map[string]func(tracker.SymphonyIssue) bool{
		"native_ref":  func(i tracker.SymphonyIssue) bool { return i.NativeRef == nil },
		"description": func(i tracker.SymphonyIssue) bool { return i.Description == nil },
		"priority":    func(i tracker.SymphonyIssue) bool { return i.Priority == nil },
		"branch_name": func(i tracker.SymphonyIssue) bool { return i.BranchName == nil },
		"url":         func(i tracker.SymphonyIssue) bool { return i.URL == nil },
		"assignee_id": func(i tracker.SymphonyIssue) bool { return i.AssigneeID == nil },
		"created_at":  func(i tracker.SymphonyIssue) bool { return i.CreatedAt == nil },
		"updated_at":  func(i tracker.SymphonyIssue) bool { return i.UpdatedAt == nil },
		"labels":      func(i tracker.SymphonyIssue) bool { return i.Labels != nil && len(i.Labels) == 0 },
		"blocked_by":  func(i tracker.SymphonyIssue) bool { return i.BlockedBy != nil && len(i.BlockedBy) == 0 },
	}
	var rows, ids, fields []string
	for _, tc := range []struct{ field, value string }{
		{"native_ref", `["T-1"]`},
		{"native_ref", `"T-1"`},
		{"description", `{}`},
		{"priority", `"high"`},
		{"priority", `1.5`},
		{"branch_name", `false`},
		{"url", `[]`},
		{"assignee_id", `9`},
		{"created_at", `"yesterday"`},
		{"updated_at", `1768266123`},
		{"labels", `"backend"`},
		{"labels", `[" ",null,3]`},
		{"blocked_by", `{"id":"dep"}`},
		{"blocked_by", `[null,{},"dep"]`},
		{"labels", ""},
		{"blocked_by", ""},
		{"priority", ""},
	} {
		id := strconv.Itoa(len(rows))
		rows, ids, fields = append(rows, symphonyRow(id, tc.field, tc.value)), append(ids, id), append(fields, tc.field)
	}
	reader, _ := symphonyFixture(t, "cat reply", symphonyReply(rows...))
	byState, err := reader.FetchIssuesByStates(t.Context(), []string{"Todo"})
	if err != nil {
		t.Fatal(err)
	}
	byID, err := reader.FetchIssuesByIDs(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]tracker.SymphonyIssue{"state list": byState, "ID refresh": byID} {
		if !slices.Equal(issueIDs(got), ids) {
			t.Fatalf("%s hid records: %v", name, issueIDs(got))
		}
		for i, issue := range got {
			for field, isAbsent := range absent {
				if want := field == fields[i]; isAbsent(issue) != want {
					t.Errorf("%s row %s: %s absent = %t, want %t", name, rows[i], field, !want, want)
				}
			}
		}
	}
}

// §17.3: pagination order, label normalization, full snapshots by opaque ID,
// and native_ref preservation.
func TestSymphony173SnapshotsPreserveProviderData(t *testing.T) {
	t.Parallel()
	const ref = `{"project":{"item":"PVTI_1","n":9007199254740993},"ticket":"T-77"}`
	rows := []string{
		symphonyRow("9", "state", `" TODO "`),
		symphonyRow("board/Item 7", "native_ref", ref),
		symphonyRow("1", "labels", `[" Fix ","fix","","Área","B"]`),
		symphonyRow("5", "dispatchable", "false"),
	}
	want := []string{"9", "board/Item 7", "1", "5"}
	reader, dir := symphonyFixture(t, `printf '%s\n' "$request" >> requests; echo "diagnostic {" >&2; cat reply`, symphonyReply(rows...))
	byState, err := reader.FetchIssuesByStates(t.Context(), []string{"Todo", "In Review"})
	if err != nil || !slices.Equal(issueIDs(byState), want) {
		t.Fatalf("state list = %v, %v; want provider order %v", issueIDs(byState), err, want)
	}
	byID, err := reader.FetchIssuesByIDs(t.Context(), want)
	if err != nil {
		t.Fatal(err)
	}
	stateJSON, _ := json.Marshal(byState)
	idJSON, _ := json.Marshal(byID)
	if !bytes.Equal(stateJSON, idJSON) {
		t.Errorf("ID refresh is not the full snapshot:\n%s\n%s", idJSON, stateJSON)
	}
	if byState[0].State != " TODO " {
		t.Errorf("state = %q, want native spelling", byState[0].State)
	}
	if got, err := json.Marshal(byState[1].NativeRef); err != nil || string(got) != ref || byState[1].Issue().NativeRef == nil {
		t.Errorf("native_ref = %s, %v; want %s", got, err, ref)
	}
	if got := byState[2].Labels; !slices.Equal(got, []string{"fix", "área", "b"}) {
		t.Errorf("labels = %q", got)
	}
	if byState[3].Dispatchable {
		t.Error("explicit dispatchable=false was lost")
	}
	requests, err := os.ReadFile(filepath.Join(dir, "requests")) // #nosec G304 -- test-owned file
	if err != nil {
		t.Fatal(err)
	}
	wantRequests := `{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["Todo","In Review"]}}
{"version":1,"method":"fetch_issues_by_ids","actor":"","params":{"issue_ids":["9","board/Item 7","1","5"]}}
`
	if string(requests) != wantRequests {
		t.Errorf("requests = %s", requests)
	}
}

// §17.3: error mapping covers config, request, non-success response, malformed
// payload, pagination, and rate limiting.
func TestSymphony173ErrorMapping(t *testing.T) {
	t.Parallel()
	valid := symphonyReply(symphonyRow("a", "", "-"))
	for _, tc := range []struct{ name, body, reply, category, message string }{
		{"request/nonzero exit after a full reply", "cat reply; exit 3", valid, "tracker_request", "exit status 3"},
		{"request/killed", "cat reply; kill -9 $$", valid, "tracker_request", "killed"},
		{"response/empty stdout", "cat reply", "", "tracker_response", "decode"},
		{"response/truncated", "cat reply", valid[:len(valid)-2], "tracker_response", "decode"},
		{"response/second object", "cat reply", valid + valid, "tracker_response", "decode"},
		{"response/version", "cat reply", `{"version":2,"result":[]}`, "tracker_response", "protocol version 2"},
		{"response/null result", "cat reply", `{"version":1,"result":null}`, "tracker_response", "must not be null"},
		{"response/no result", "cat reply", `{"version":1}`, "tracker_response", "result"},
		{"response/object result", "cat reply", `{"version":1,"result":{}}`, "tracker_response", "result"},
		{"response/result and error", "cat reply", `{"version":1,"result":[],"error":{"code":"tracker_status","message":"x"}}`, "tracker_response", "both"},
		{"response/uncategorized error", "cat reply", `{"version":1,"error":{"message":"odd failure"}}`, "tracker_response", "odd failure"},
		{"status", "cat reply", `{"version":1,"error":{"code":"tracker_status","message":"provider said 502"}}`, "tracker_status", "provider said 502"},
		{"pagination", "cat reply", `{"version":1,"error":{"code":"tracker_pagination","message":"page 2 lost"}}`, "tracker_pagination", "page 2 lost"},
		{"rate limited", "cat reply", `{"version":1,"error":{"code":"tracker_rate_limited","message":"slow down"}}`, "tracker_rate_limited", "slow down"},
		{"missing secret", "cat reply", `{"version":1,"error":{"code":"missing_tracker_secret","message":"set BOARD_TOKEN"}}`, "missing_tracker_secret", "set BOARD_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader, _ := symphonyFixture(t, tc.body, tc.reply)
			for op, read := range map[string]func(context.Context, []string) ([]tracker.SymphonyIssue, error){
				"states": reader.FetchIssuesByStates, "ids": reader.FetchIssuesByIDs,
			} {
				got, err := read(t.Context(), []string{"a"})
				wantCategory(t, got, err, tc.category)
				if err == nil || !strings.Contains(err.Error(), tc.message) {
					t.Errorf("%s error = %v, want message %q", op, err, tc.message)
				}
			}
		})
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plain"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		argv []string
		cwd  string
	}{
		{"no command", nil, dir},
		{"blank executable", []string{" "}, dir},
		{"NUL argument", []string{"sh", "a\x00b"}, dir},
		{"missing executable", []string{"./absent"}, dir},
		{"not executable", []string{"./plain"}, dir},
		{"missing directory", []string{"sh"}, filepath.Join(dir, "absent")},
		{"directory is a file", []string{"sh"}, filepath.Join(dir, "plain")},
	} {
		t.Run("config/"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := tracker.NewSymphonyCommand(tc.argv, tc.cwd)
			wantCategory(t, nil, err, "invalid_tracker_config")
		})
	}
}

// §17.3 request errors: a canceled read reports a transport failure and leaves
// no adapter process behind.
func TestSymphony173CanceledReadStopsAdapter(t *testing.T) {
	t.Parallel()
	reader, dir := symphonyFixture(t, "sleep 60 & echo $$ > pid.tmp; mv pid.tmp pid; wait", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		issues []tracker.SymphonyIssue
		err    error
	}
	done := make(chan result, 1)
	go func() {
		issues, err := reader.FetchIssuesByIDs(ctx, []string{"a"})
		done <- result{issues, err}
	}()
	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(5 * time.Millisecond) {
		if raw, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil { // #nosec G304 -- test-owned file
			if pid, err = strconv.Atoi(strings.TrimSpace(string(raw))); err != nil {
				t.Fatal(err)
			}
		} else if time.Now().After(deadline) {
			t.Fatal("adapter did not start")
		}
	}
	cancel()
	select {
	case got := <-done:
		wantCategory(t, got.issues, got.err, "tracker_request")
		if !errors.Is(got.err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled read did not return")
	}
	for deadline := time.Now().Add(5 * time.Second); proc.GroupAlive(pid); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			t.Fatal("adapter process group outlived the canceled read")
		}
	}
}

// §15.3 for §17.3 errors: the adapter reads its credential from its own
// environment, and nothing it leaks outside the error message is surfaced.
func TestSymphony173FailuresDoNotExposeSecrets(t *testing.T) {
	const secret = "canary-credential-93d1" // #nosec G101 -- fake credential
	t.Setenv("LAMBE_TEST_BOARD_TOKEN", secret)
	bad := `{"id":"x","title":"$LAMBE_TEST_BOARD_TOKEN","native_ref":{"t":"$LAMBE_TEST_BOARD_TOKEN"}}`
	for _, tc := range []struct{ name, body string }{
		{"stderr and nonzero exit", `echo "auth $LAMBE_TEST_BOARD_TOKEN" >&2; exit 4`},
		{"malformed stdout", `echo "$LAMBE_TEST_BOARD_TOKEN"`},
		{"wrong result type", `echo "{\"version\":1,\"result\":\"$LAMBE_TEST_BOARD_TOKEN\"}"`},
		{"malformed row", fmt.Sprintf(`printf '%%s\n' "{\"version\":1,\"result\":[%s]}"`, strings.ReplaceAll(bad, `"`, `\"`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			body := fmt.Sprintf("[ \"$LAMBE_TEST_BOARD_TOKEN\" = %s ] && : > authenticated\n", secret) + tc.body
			reader, dir := symphonyFixture(t, body, "")
			_, stateErr := reader.FetchIssuesByStates(t.Context(), []string{"Todo"})
			_, idErr := reader.FetchIssuesByIDs(t.Context(), []string{"x"})
			if idErr == nil {
				t.Fatal("ID refresh succeeded")
			}
			if _, err := os.Stat(filepath.Join(dir, "authenticated")); err != nil {
				t.Fatalf("adapter did not receive its credential: %v", err)
			}
			if out := fmt.Sprint(stateErr, idErr, logs.String()); strings.Contains(out, secret) {
				t.Errorf("credential surfaced: %s", out)
			}
		})
	}
}
