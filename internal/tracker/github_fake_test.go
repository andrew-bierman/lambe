package tracker_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// The fake gh executable is this test binary re-executed with an environment
// variable set by a generated wrapper script. init runs before testing.Main,
// so child invocations serve the fake protocol and exit without running tests.
func init() {
	if statePath := os.Getenv("LAMBE_FAKE_GH_STATE"); statePath != "" {
		os.Exit(runFakeGH(statePath, os.Args[1:]))
	}
}

type fakeGHState struct {
	Owner        string         `json:"owner"`
	ProjectID    string         `json:"project_id"`
	ProjectTitle string         `json:"project_title"`
	Options      []fakeGHOption `json:"options"`
	Items        []fakeGHItem   `json:"items"`
	Calls        []string       `json:"calls"`
	FailGraphQL  bool           `json:"fail_graphql"`
	FailComment  bool           `json:"fail_comment"`
	RateLimited  bool           `json:"rate_limited"`
}

type fakeGHOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type fakeGHItem struct {
	NodeID    string   `json:"node_id"`
	Repo      string   `json:"repo"`
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels"`
	Assignees []string `json:"assignees"`
	Status    string   `json:"status"`
	Priority  string   `json:"priority"`
	State     string   `json:"state"`
	URL       string   `json:"url"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
	Comments  []string `json:"comments,omitempty"`
}

func defaultFakeOptions() []fakeGHOption {
	return []fakeGHOption{
		{ID: "opt_todo", Name: "Todo"},
		{ID: "opt_progress", Name: "In progress"},
		{ID: "opt_review", Name: "In review"},
		{ID: "opt_blocked", Name: "Blocked"},
		{ID: "opt_done", Name: "Done"},
	}
}

func fakeGHStateFile(t *testing.T, state fakeGHState) string {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "gh-state.json")
	if state.Owner == "" {
		state.Owner = "andrew-bierman"
	}
	if state.ProjectID == "" {
		state.ProjectID = "PVT_fake"
	}
	if state.ProjectTitle == "" {
		state.ProjectTitle = "hq"
	}
	if state.Options == nil {
		state.Options = defaultFakeOptions()
	}
	for i := range state.Items {
		item := &state.Items[i]
		if item.NodeID == "" {
			item.NodeID = fmt.Sprintf("PVTI_fake_%d", i+1)
		}
		if item.URL == "" {
			item.URL = fmt.Sprintf("https://github.com/%s/issues/%d", item.Repo, item.Number)
		}
		if item.State == "" {
			item.State = "OPEN"
		}
		if item.CreatedAt == "" {
			item.CreatedAt = "2026-01-13T01:02:03Z"
		}
		if item.UpdatedAt == "" {
			item.UpdatedAt = item.CreatedAt
		}
	}
	if err := saveFakeState(statePath, &state); err != nil {
		panic(err)
	}
	return statePath
}

func writeFakeGHWrapper(t *testing.T, statePath string) string {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	script := "#!/bin/sh\nexport LAMBE_FAKE_GH_STATE='" + strings.ReplaceAll(statePath, "'", `'\''`) + "'\nexec '" + strings.ReplaceAll(exe, "'", `'\''`) + "' \"$@\"\n"
	wrapper := filepath.Join(dir, "gh")
	tracker.WriteExecutable(t, wrapper, script)
	return wrapper
}

func saveFakeState(path string, state *fakeGHState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil { // #nosec G703 -- state path is a test fixture under TMPDIR.
		return err
	}
	return os.Rename(tmp, path) // #nosec G703 -- state path is a test fixture under TMPDIR.
}

func lockFakeState(path string) (func(), error) {
	lock := path + ".lock"
	for range 2000 {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 G703 -- state path is a test fixture under TMPDIR.
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lock) }, nil // #nosec G703 -- lock path is a test fixture under TMPDIR.
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil, fmt.Errorf("fake gh state lock timeout")
}

func runFakeGH(statePath string, args []string) int {
	unlock, err := lockFakeState(statePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer unlock()
	data, err := os.ReadFile(statePath) // #nosec G304 G703 -- state path is a test fixture under TMPDIR.
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var state fakeGHState
	if err := json.Unmarshal(data, &state); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	state.Calls = append(state.Calls, strings.Join(args, " "))
	code, out, errOut := handleFakeGHCommand(&state, args)
	if saveErr := saveFakeState(statePath, &state); saveErr != nil {
		fmt.Fprintln(os.Stderr, saveErr)
		return 1
	}
	if out != "" {
		if _, err := fmt.Fprint(os.Stdout, out); err != nil {
			return 1
		}
	}
	if errOut != "" {
		fmt.Fprintln(os.Stderr, errOut)
	}
	return code
}

func handleFakeGHCommand(state *fakeGHState, args []string) (int, string, string) {
	if len(args) == 0 {
		return 1, "", "missing command"
	}
	if state.RateLimited {
		return 1, "", "GraphQL: API rate limit already exceeded for user ID 1."
	}
	switch args[0] {
	case "api":
		return fakeGraphQL(state, args)
	case "project":
		if len(args) < 2 {
			return 1, "", "project subcommand required"
		}
		switch args[1] {
		case "item-list":
			return fakeItemList(state, args[2:])
		case "field-list":
			return fakeFieldList(state, args[2:])
		case "item-add":
			return fakeItemAdd(state, args[2:])
		case "item-edit":
			return fakeItemEdit(state, args[2:])
		default:
			return 1, "", "unknown project subcommand " + args[1]
		}
	case "issue":
		if len(args) < 2 {
			return 1, "", "issue subcommand required"
		}
		switch args[1] {
		case "edit":
			return fakeIssueEdit(state, args[2:])
		case "comment":
			return fakeIssueComment(state, args[2:])
		case "close":
			return fakeIssueClose(state, args[2:])
		case "create":
			return fakeIssueCreate(state, args[2:])
		default:
			return 1, "", "unknown issue subcommand " + args[1]
		}
	default:
		return 1, "", "unknown command " + args[0]
	}
}

func fakeFlag(args []string, names ...string) (string, bool) {
	for i := 0; i < len(args); i++ {
		for _, name := range names {
			if args[i] == name && i+1 < len(args) {
				return args[i+1], true
			}
			if strings.HasPrefix(args[i], name+"=") {
				return strings.TrimPrefix(args[i], name+"="), true
			}
		}
	}
	return "", false
}

func fakePositional(args []string, skipFlags map[string]bool) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			if !strings.Contains(args[i], "=") && i+1 < len(args) {
				i++
			}
			continue
		}
		_ = skipFlags
		out = append(out, args[i])
	}
	return out
}

func fakeFindItemByURL(state *fakeGHState, url string) *fakeGHItem {
	for i := range state.Items {
		if state.Items[i].URL == url {
			return &state.Items[i]
		}
	}
	return nil
}

func fakeFindItemByNumber(state *fakeGHState, repo string, number int) *fakeGHItem {
	for i := range state.Items {
		if state.Items[i].Repo == repo && state.Items[i].Number == number {
			return &state.Items[i]
		}
	}
	return nil
}

func fakeGraphQL(state *fakeGHState, args []string) (int, string, string) {
	if state.FailGraphQL {
		return 1, "", "graphql unavailable"
	}
	query, _ := fakeFlag(args, "-f", "--raw-field")
	_ = query
	statusField, _ := fakeFlag(args, "-f", "--raw-field")
	_ = statusField
	for i := 0; i < len(args); i++ {
		if args[i] == "-f" && strings.HasPrefix(args[i+1], "statusField=") {
			statusField = strings.TrimPrefix(args[i+1], "statusField=")
		}
	}
	if statusField == "" {
		statusField = "Status"
	}
	type fieldValue struct {
		Name     string `json:"name,omitempty"`
		OptionID string `json:"optionId,omitempty"`
		Field    *struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"field,omitempty"`
	}
	type content struct {
		Typename   string `json:"__typename"`
		Number     int    `json:"number"`
		Title      string `json:"title"`
		Body       string `json:"body"`
		State      string `json:"state"`
		URL        string `json:"url"`
		CreatedAt  string `json:"createdAt"`
		UpdatedAt  string `json:"updatedAt"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Assignees struct {
			Nodes []struct {
				Login string `json:"login"`
			} `json:"nodes"`
		} `json:"assignees"`
	}
	type node struct {
		ID          string   `json:"id"`
		Content     *content `json:"content"`
		FieldValues struct {
			Nodes []fieldValue `json:"nodes"`
		} `json:"fieldValues"`
	}
	nodes := make([]node, 0, len(state.Items))
	for _, item := range state.Items {
		n := node{ID: item.NodeID}
		c := &content{
			Typename:  "Issue",
			Number:    item.Number,
			Title:     item.Title,
			Body:      item.Body,
			State:     item.State,
			URL:       item.URL,
			CreatedAt: item.CreatedAt,
			UpdatedAt: item.UpdatedAt,
			Repository: &struct {
				NameWithOwner string `json:"nameWithOwner"`
			}{NameWithOwner: item.Repo},
		}
		for _, l := range item.Labels {
			c.Labels.Nodes = append(c.Labels.Nodes, struct {
				Name string `json:"name"`
			}{Name: l})
		}
		for _, a := range item.Assignees {
			c.Assignees.Nodes = append(c.Assignees.Nodes, struct {
				Login string `json:"login"`
			}{Login: a})
		}
		n.Content = c
		if item.Status != "" {
			optionID := ""
			for _, opt := range state.Options {
				if strings.EqualFold(opt.Name, item.Status) {
					optionID = opt.ID
					break
				}
			}
			n.FieldValues.Nodes = append(n.FieldValues.Nodes, fieldValue{
				Name: item.Status, OptionID: optionID,
				Field: &struct {
					Name string `json:"name"`
					ID   string `json:"id"`
				}{Name: statusField, ID: "PVTSSF_status"},
			})
		}
		if item.Priority != "" {
			n.FieldValues.Nodes = append(n.FieldValues.Nodes, fieldValue{
				Name: item.Priority,
				Field: &struct {
					Name string `json:"name"`
					ID   string `json:"id"`
				}{Name: "Priority", ID: "PVTSSF_priority"},
			})
		}
		nodes = append(nodes, n)
	}
	options := make([]map[string]string, 0, len(state.Options))
	for _, opt := range state.Options {
		options = append(options, map[string]string{"id": opt.ID, "name": opt.Name})
	}
	if ids := fakeNodeIDs(args); len(ids) > 0 {
		picked := make([]any, 0, len(ids))
		for _, id := range ids {
			var found any
			for _, n := range nodes {
				if n.ID != id {
					continue
				}
				one := map[string]any{"id": n.ID, "content": n.Content}
				for _, v := range n.FieldValues.Nodes {
					one[map[bool]string{true: "priority", false: "status"}[v.Field.Name == "Priority"]] = v
				}
				found = one
			}
			picked = append(picked, found)
		}
		data, err := json.Marshal(map[string]any{"data": map[string]any{"nodes": picked}})
		if err != nil {
			return 1, "", err.Error()
		}
		return 0, string(data), ""
	}
	resp := map[string]any{
		"data": map[string]any{
			"repositoryOwner": map[string]any{
				"projectV2": map[string]any{
					"id":    state.ProjectID,
					"title": state.ProjectTitle,
					"field": map[string]any{
						"id": "PVTSSF_status", "name": statusField, "options": options,
					},
					"items": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes":    nodes,
					},
				},
			},
		},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return 1, "", err.Error()
	}
	return 0, string(data), ""
}

func fakeNodeIDs(args []string) []string {
	var ids []string
	for _, arg := range args {
		if id, ok := strings.CutPrefix(arg, "ids[]="); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func fakeItemList(state *fakeGHState, _ []string) (int, string, string) {
	items := make([]map[string]any, 0, len(state.Items))
	for _, item := range state.Items {
		content := map[string]any{
			"__typename": "Issue",
			"number":     item.Number,
			"title":      item.Title,
			"body":       item.Body,
			"state":      item.State,
			"url":        item.URL,
			"repository": map[string]any{"nameWithOwner": item.Repo},
			"createdAt":  item.CreatedAt,
			"updatedAt":  item.UpdatedAt,
		}
		items = append(items, map[string]any{
			"id":         item.NodeID,
			"status":     item.Status,
			"priority":   item.Priority,
			"title":      item.Title,
			"repository": item.Repo,
			"url":        item.URL,
			"labels":     item.Labels,
			"assignees":  item.Assignees,
			"content":    content,
		})
	}
	data, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		return 1, "", err.Error()
	}
	return 0, string(data), ""
}

func fakeFieldList(state *fakeGHState, _ []string) (int, string, string) {
	options := make([]map[string]string, 0, len(state.Options))
	for _, opt := range state.Options {
		options = append(options, map[string]string{"id": opt.ID, "name": opt.Name})
	}
	fields := []map[string]any{{
		"id":      "PVTSSF_status",
		"name":    "Status",
		"options": options,
	}}
	data, err := json.Marshal(map[string]any{"fields": fields})
	if err != nil {
		return 1, "", err.Error()
	}
	return 0, string(data), ""
}

func fakeItemAdd(state *fakeGHState, args []string) (int, string, string) {
	url, _ := fakeFlag(args, "--url", "-u")
	if url == "" {
		return 1, "", "item-add: --url required"
	}
	if existing := fakeFindItemByURL(state, url); existing != nil {
		return 0, fmt.Sprintf(`{"id":%q}`, existing.NodeID), ""
	}
	repo, number := fakeParseIssueURL(url)
	next := len(state.Items) + 1
	item := fakeGHItem{
		NodeID:    fmt.Sprintf("PVTI_fake_%d", next),
		Repo:      repo,
		Number:    number,
		Title:     fmt.Sprintf("issue-%d", number),
		URL:       url,
		State:     "OPEN",
		CreatedAt: "2026-01-13T01:02:03Z",
		UpdatedAt: "2026-01-13T01:02:03Z",
	}
	state.Items = append(state.Items, item)
	return 0, fmt.Sprintf(`{"id":%q}`, item.NodeID), ""
}

func fakeItemEdit(state *fakeGHState, args []string) (int, string, string) {
	url, _ := fakeFlag(args, "--url")
	id, _ := fakeFlag(args, "--id")
	value, _ := fakeFlag(args, "--value")
	if url == "" && id == "" {
		return 1, "", "item-edit: --url or --id required"
	}
	var item *fakeGHItem
	if url != "" {
		item = fakeFindItemByURL(state, url)
	} else {
		for i := range state.Items {
			if state.Items[i].NodeID == id {
				item = &state.Items[i]
				break
			}
		}
	}
	if item == nil {
		return 1, "", "item-edit: item not found"
	}
	if value == "" {
		return 1, "", "item-edit: --value required"
	}
	actual := value
	for _, opt := range state.Options {
		if strings.EqualFold(opt.Name, value) {
			actual = opt.Name
			break
		}
	}
	item.Status = actual
	return 0, "", ""
}

func fakeParseIssueURL(url string) (string, int) {
	parts := strings.Split(strings.TrimPrefix(url, "https://github.com/"), "/")
	if len(parts) < 3 {
		return "", 0
	}
	n, _ := strconv.Atoi(parts[2])
	return parts[0] + "/" + parts[1], n
}

func fakeIssueEdit(state *fakeGHState, args []string) (int, string, string) {
	repo, _ := fakeFlag(args, "--repo", "-R")
	pos := fakePositional(args, nil)
	if len(pos) < 1 {
		return 1, "", "issue edit: number required"
	}
	number, _ := strconv.Atoi(pos[0])
	item := fakeFindItemByNumber(state, repo, number)
	if item == nil {
		return 1, "", "issue edit: issue not found"
	}
	if body, ok := fakeFlag(args, "--body", "-b"); ok {
		item.Body = body
	}
	if add, ok := fakeFlag(args, "--add-label", "-a"); ok {
		for _, label := range strings.Split(add, ",") {
			label = strings.TrimSpace(label)
			found := false
			for _, existing := range item.Labels {
				if strings.EqualFold(existing, label) {
					found = true
					break
				}
			}
			if !found && label != "" {
				item.Labels = append(item.Labels, label)
			}
		}
	}
	if remove, ok := fakeFlag(args, "--remove-label", "-r"); ok {
		for _, label := range strings.Split(remove, ",") {
			out := item.Labels[:0]
			for _, existing := range item.Labels {
				if !strings.EqualFold(existing, strings.TrimSpace(label)) {
					out = append(out, existing)
				}
			}
			item.Labels = out
		}
	}
	return 0, "", ""
}

func fakeIssueComment(state *fakeGHState, args []string) (int, string, string) {
	if state.FailComment {
		return 1, "", "comment rejected"
	}
	repo, _ := fakeFlag(args, "--repo", "-R")
	body, _ := fakeFlag(args, "--body", "-b")
	pos := fakePositional(args, nil)
	if len(pos) < 1 {
		return 1, "", "issue comment: number required"
	}
	number, _ := strconv.Atoi(pos[0])
	item := fakeFindItemByNumber(state, repo, number)
	if item == nil {
		return 1, "", "issue comment: issue not found"
	}
	item.Comments = append(item.Comments, body)
	return 0, "", ""
}

func fakeIssueClose(state *fakeGHState, args []string) (int, string, string) {
	repo, _ := fakeFlag(args, "--repo", "-R")
	pos := fakePositional(args, nil)
	if len(pos) < 1 {
		return 1, "", "issue close: number required"
	}
	number, _ := strconv.Atoi(pos[0])
	item := fakeFindItemByNumber(state, repo, number)
	if item == nil {
		return 1, "", "issue close: issue not found"
	}
	item.State = "CLOSED"
	return 0, "", ""
}

func fakeIssueCreate(state *fakeGHState, args []string) (int, string, string) {
	repo, _ := fakeFlag(args, "--repo", "-R")
	title, _ := fakeFlag(args, "--title", "-t")
	body, _ := fakeFlag(args, "--body", "-b")
	if repo == "" || title == "" {
		return 1, "", "issue create: --repo and --title required"
	}
	number := 1
	for _, item := range state.Items {
		if item.Repo == repo && item.Number >= number {
			number = item.Number + 1
		}
	}
	var labels []string
	if raw, ok := fakeFlag(args, "--label", "-l"); ok {
		for _, label := range strings.Split(raw, ",") {
			if label = strings.TrimSpace(label); label != "" {
				labels = append(labels, label)
			}
		}
	}
	url := fmt.Sprintf("https://github.com/%s/issues/%d", repo, number)
	state.Items = append(state.Items, fakeGHItem{
		NodeID:    fmt.Sprintf("PVTI_fake_%d", len(state.Items)+1),
		Repo:      repo,
		Number:    number,
		Title:     title,
		Body:      body,
		Labels:    labels,
		State:     "OPEN",
		URL:       url,
		CreatedAt: "2026-01-13T01:02:03Z",
		UpdatedAt: "2026-01-13T01:02:03Z",
	})
	return 0, url + "\n", ""
}
