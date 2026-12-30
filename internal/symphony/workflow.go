// Package symphony implements the Symphony-conformant core loop: the
// WORKFLOW.md loader with hot reload, sanitized per-issue workspaces with
// the four lifecycle hooks, strict prompt rendering, the retry queue,
// reconciliation, and the tick orchestration that ties them together. Agent
// execution and completion gates are narrow interfaces implemented by other
// packages; this package never spawns an agent itself.
package symphony

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/fsnotify/fsnotify"
	"github.com/knadh/koanf/parsers/yaml"
	yamlnode "go.yaml.in/yaml/v3"
)

// The workflow file error classes of Symphony §5.5. Loader and ParseWorkflow
// errors match them with errors.Is. An invalid value in a file that does parse
// is a plain error.
var (
	// ErrMissingWorkflowFile reports a WORKFLOW.md that cannot be read.
	ErrMissingWorkflowFile = errors.New("missing_workflow_file")
	// ErrWorkflowParse reports front matter that is not valid YAML.
	ErrWorkflowParse = errors.New("workflow_parse_error")
	// ErrFrontMatterNotMap reports front matter that is YAML but not a map.
	ErrFrontMatterNotMap = errors.New("workflow_front_matter_not_a_map")
)

// HookName names one of the four workspace lifecycle hooks.
type HookName string

// The four lifecycle hooks. Semantics per hook are enforced by the
// WorkspaceManager, not here.
const (
	HookAfterCreate  HookName = "after_create"
	HookBeforeRun    HookName = "before_run"
	HookAfterRun     HookName = "after_run"
	HookBeforeRemove HookName = "before_remove"
)

// Defaults from the Symphony specification: hooks time out after 60s and a
// run may take up to 20 turns.
const (
	DefaultMaxTurns            = 20
	DefaultMaxConcurrentAgents = 10
	DefaultHookTimeout         = 60 * time.Second
)

// Revision is the content hash of one WORKFLOW.md revision. It is pinned to
// an attempt at claim time so an in-flight run is judged under the workflow
// it started with, while a reload applies from the next claim.
type Revision string

// Workflow is one parsed WORKFLOW.md: front matter (hooks, turn cap, hook
// timeout, tracker rules) plus the prompt body, identified by its content revision.
type Workflow struct {
	Hooks               map[HookName]string
	PromptBody          string
	MaxTurns            int
	MaxConcurrentAgents int
	// MaxConcurrentAgentsByState limits workers in a provider-native state.
	MaxConcurrentAgentsByState map[string]int
	HookTimeout                time.Duration
	// MaxRetryBackoff caps future failure retries for this workflow.
	MaxRetryBackoff time.Duration
	// RequiredLabels is the spec-mandated tracker.required_labels list.
	// An issue must carry every listed label to be dispatched or continued.
	RequiredLabels []string
	// TrackerKind and TrackerProvider select the adapter in Symphony mode.
	TrackerKind     string
	TrackerProvider map[string]any
	// TrackerSecretEnv names credentials available only to the tracker adapter.
	TrackerSecretEnv []string
	// TrackerActiveStates and TrackerTerminalStates are provider-native states.
	TrackerActiveStates   []tracker.State
	TrackerTerminalStates []tracker.State
	// PollInterval and WorkspaceRoot configure Symphony's scheduler.
	PollInterval  time.Duration
	WorkspaceRoot string
	// CodexCommand is the shell command launched in the issue workspace.
	CodexCommand      string
	CodexReadTimeout  time.Duration
	CodexTurnTimeout  time.Duration
	CodexStallTimeout time.Duration
	// Codex policy overrides retain the JSON shapes defined by the app server.
	CodexApprovalPolicy    json.RawMessage
	CodexThreadSandbox     string
	CodexTurnSandboxPolicy json.RawMessage
	Revision               Revision
	Name                   string
	GateSpec               json.RawMessage
	// Extensions holds the front-matter keys in ExtensionKeys as parsed. The
	// daemon resolves them into Run at claim time; they are not checkpointed.
	Extensions map[string]any `json:"-"`
	// Run holds the resolved per-run settings; nil inherits everything.
	Run *RunSettings `json:",omitempty"`
	// Stages is the multi-stage graph, in the order declared. Empty runs
	// PromptBody as the single prompt.
	Stages []Stage `json:",omitempty"`
}

// ExtensionKeys are the front-matter keys Lambe adds to the Symphony schema.
// The Symphony profile ignores them.
var ExtensionKeys = []string{"harness", "model", "fallback_harness", "env", "gates", "supervisor"}

// EnvLookup resolves an environment variable name to its value, reporting
// whether it was set. It is a parameter so tests can fix the environment.
type EnvLookup func(name string) (string, bool)

// OSEnv is the process-environment EnvLookup.
func OSEnv(name string) (string, bool) {
	v, ok := os.LookupEnv(name)
	return v, ok
}

// hookNames is the closed set of front-matter hook keys.
var hookNames = map[HookName]bool{
	HookAfterCreate:  true,
	HookBeforeRun:    true,
	HookAfterRun:     true,
	HookBeforeRemove: true,
}

// MaxWorkflowBytes bounds WORKFLOW.md. Duplicate-key handling in the YAML
// parser is quadratic, so a malformed or hostile file must not be able to hang
// the daemon.
const MaxWorkflowBytes = 1 << 20

// ParseWorkflow parses WORKFLOW.md content: YAML front matter between ---
// delimiters followed by the prompt body. Front-matter string values undergo
// $VAR / ${VAR} / ${VAR:-default} environment resolution; a referenced
// variable that is unset without a default is an error. The returned
// Workflow carries the content hash as its Revision.
func ParseWorkflow(content []byte, env EnvLookup) (*Workflow, error) {
	if len(content) > MaxWorkflowBytes {
		return nil, fmt.Errorf("WORKFLOW.md is larger than %d bytes", MaxWorkflowBytes)
	}
	front, body, err := splitFrontMatter(content)
	if err != nil {
		return nil, err
	}
	raw := map[string]any{}
	if len(front) > 0 {
		parsed, err := yaml.Parser().Unmarshal(front)
		if err != nil {
			class := ErrWorkflowParse
			var doc yamlnode.Node
			if yamlnode.Unmarshal(front, &doc) == nil && len(doc.Content) > 0 && doc.Content[0].Kind != yamlnode.MappingNode {
				class = ErrFrontMatterNotMap
			}
			return nil, fmt.Errorf("%w: parse WORKFLOW.md front matter: %w", class, err)
		}
		raw = parsed
	}
	dropNullSettings(raw)
	trackerSecrets, err := trackerSecretNames(raw)
	if err != nil {
		return nil, err
	}
	stages, err := takeStages(raw, string(body), env, trackerSecrets)
	if err != nil {
		return nil, err
	}
	// Gate commands are shell text whose variables exist only when the gate
	// runs, so they are kept as written.
	gates, hasGates := raw["gates"]
	delete(raw, "gates")
	// The shell that launches codex.command expands it. Here it is only checked
	// for tracker credentials, which that shell does not have.
	codex, _ := raw["codex"].(map[string]any)
	codexCommand, hasCodexCommand := codex["command"].(string)
	if hasCodexCommand {
		found := func(string) (string, bool) { return "", true }
		if _, err := expandEnv(codexCommand, found, trackerSecrets); err != nil {
			return nil, err
		}
		delete(codex, "command")
	}
	if err := substituteEnv(raw, env, trackerSecrets); err != nil {
		return nil, err
	}
	if hasCodexCommand {
		codex["command"] = codexCommand
	}
	if hasGates {
		raw["gates"] = gates
	}

	wf := &Workflow{
		Hooks:               map[HookName]string{},
		MaxTurns:            DefaultMaxTurns,
		MaxConcurrentAgents: DefaultMaxConcurrentAgents,
		HookTimeout:         DefaultHookTimeout,
		MaxRetryBackoff:     DefaultRetryBackoff,
		TrackerSecretEnv:    trackerSecrets,
		Stages:              stages,
		Revision:            Revision(hashContent(content)),
	}

	hooksRaw, validHooks := raw["hooks"].(map[string]any)
	if hooks, configured := raw["hooks"]; configured && hooks != nil && !validHooks {
		return nil, fmt.Errorf("WORKFLOW.md: hooks must be an object")
	}
	if validHooks {
		for _, key := range slices.Sorted(maps.Keys(hooksRaw)) { // sorted: the same file always reports the same error
			val := hooksRaw[key]
			if key == "timeout_ms" {
				continue
			}
			name := HookName(key)
			if !hookNames[name] {
				return nil, fmt.Errorf("WORKFLOW.md: unknown hook %q", key)
			}
			cmd, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("WORKFLOW.md: hook %q must be a string", key)
			}
			wf.Hooks[name] = cmd
		}
	}

	if v, ok := raw["max_turns"]; ok {
		n, err := asInt(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("WORKFLOW.md: max_turns must be a positive integer, got %v", v)
		}
		wf.MaxTurns = n
	}
	if v, ok := raw["agent"]; ok {
		agent, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("WORKFLOW.md: agent must be an object")
		}
		for _, key := range []string{"max_concurrent_agents", "max_turns"} {
			dest := map[string]*int{"max_turns": &wf.MaxTurns, "max_concurrent_agents": &wf.MaxConcurrentAgents}[key]
			if v, ok := agent[key]; ok {
				n, err := asInt(v)
				if err != nil || n < 1 {
					return nil, fmt.Errorf("WORKFLOW.md: agent.%s must be a positive integer, got %v", key, v)
				}
				*dest = n
			}
		}
		if v, ok := agent["max_retry_backoff_ms"]; ok {
			wf.MaxRetryBackoff, err = positiveMilliseconds("agent.max_retry_backoff_ms", v)
			if err != nil {
				return nil, err
			}
		}
		overrides, ok := agent["max_concurrent_agents_by_state"].(map[string]any)
		if mixed, isMixed := agent["max_concurrent_agents_by_state"].(map[any]any); isMixed {
			// YAML decodes a map with a bare numeric state name to this type.
			overrides, ok = make(map[string]any, len(mixed)), true
			for state, value := range mixed {
				overrides[fmt.Sprint(state)] = value
			}
		}
		if ok {
			wf.MaxConcurrentAgentsByState = map[string]int{}
			for state, value := range overrides {
				key := normalizeState(state)
				limit, err := asInt(value)
				if err != nil || limit < 1 || key == "" {
					continue
				}
				if prior := wf.MaxConcurrentAgentsByState[key]; prior == 0 || limit < prior {
					wf.MaxConcurrentAgentsByState[key] = limit
				}
			}
		}
	}

	timeoutKey := "hooks.timeout_ms"
	v, hasHookTimeout := hooksRaw["timeout_ms"]
	if !hasHookTimeout {
		timeoutKey = "hook_timeout_ms"
		v, hasHookTimeout = raw[timeoutKey]
	}
	if hasHookTimeout {
		wf.HookTimeout, err = positiveMilliseconds(timeoutKey, v)
		if err != nil {
			return nil, err
		}
	}

	if v, ok := raw["tracker"]; ok {
		tracker, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("WORKFLOW.md: tracker must be an object")
		}
		if labelsRaw, ok := tracker["required_labels"]; ok {
			labels, ok := labelsRaw.([]any)
			if !ok {
				return nil, fmt.Errorf("WORKFLOW.md: tracker.required_labels must be a list of strings")
			}
			for i, item := range labels {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("WORKFLOW.md: tracker.required_labels[%d] must be a string", i)
				}
				s = strings.ToLower(strings.TrimSpace(s))
				if s == "" {
					return nil, fmt.Errorf("WORKFLOW.md: tracker.required_labels[%d] must not be empty", i)
				}
				wf.RequiredLabels = append(wf.RequiredLabels, s)
			}
		}
	}

	for _, key := range ExtensionKeys {
		if v, ok := raw[key]; ok {
			if wf.Extensions == nil {
				wf.Extensions = map[string]any{}
			}
			wf.Extensions[key] = v
		}
	}

	wf.PromptBody = strings.TrimLeft(string(body), "\r\n")
	if err := workflowSettings(raw, wf); err != nil {
		return nil, err
	}
	return wf, nil
}

// dropNullSettings removes null Symphony settings, so that a key whose value is
// left empty or commented out gets its default. Extension keys and the
// adapter-owned contents of tracker.provider are left alone.
func dropNullSettings(raw map[string]any) {
	for _, key := range []string{"tracker", "polling", "workspace", "hooks", "agent", "codex", "max_turns", "hook_timeout_ms"} {
		if fields, ok := raw[key].(map[string]any); ok {
			maps.DeleteFunc(fields, func(_ string, value any) bool { return value == nil })
		} else if raw[key] == nil {
			delete(raw, key)
		}
	}
}

func positiveMilliseconds(key string, value any) (time.Duration, error) {
	n, err := asInt(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("WORKFLOW.md: %s must be a positive integer, got %v", key, value)
	}
	if int64(n) > math.MaxInt64/int64(time.Millisecond) {
		return 0, fmt.Errorf("WORKFLOW.md: %s is too large, got %v", key, value)
	}
	return time.Duration(n) * time.Millisecond, nil
}

func normalizeState(state string) string {
	return strings.ToLower(strings.TrimSpace(state))
}

var (
	utf8BOM     = []byte("\ufeff")
	crlfBytes   = []byte("\r\n")
	lfBytes     = []byte("\n")
	frontDash   = []byte("---")
	frontEllips = []byte("...")
)

func normalizeCRLFBytes(b []byte) []byte {
	if !bytes.Contains(b, crlfBytes) {
		return b
	}
	return bytes.ReplaceAll(b, crlfBytes, lfBytes)
}

func nextRawLine(b []byte, pos int) (line []byte, next int, hasNL bool) {
	if i := bytes.IndexByte(b[pos:], '\n'); i >= 0 {
		end := pos + i
		next = end + 1
		if end > pos && b[end-1] == '\r' {
			end--
		}
		return b[pos:end], next, true
	}
	return b[pos:], len(b), false
}

// splitFrontMatter separates the optional leading YAML front matter from
// the body. Front matter is the block between an opening line of --- and a
// closing line of --- or .... A UTF-8 byte order mark and trailing blanks on
// a delimiter are ignored: reading either as "no front matter" would send the
// configuration to the agent as its prompt.
func splitFrontMatter(content []byte) (front, body []byte, err error) {
	content = bytes.TrimPrefix(content, utf8BOM)
	first, pos, hasNL := nextRawLine(content, 0)
	if !bytes.Equal(bytes.TrimRight(first, " \t"), frontDash) {
		return nil, content, nil
	}
	if !hasNL {
		return nil, nil, fmt.Errorf("%w: WORKFLOW.md: unterminated front matter", ErrWorkflowParse)
	}
	frontStart := pos
	for pos <= len(content) {
		lineStart := pos
		line, next, lineHasNL := nextRawLine(content, pos)
		trimmed := bytes.TrimRight(line, " \t")
		if bytes.Equal(trimmed, frontDash) || bytes.Equal(trimmed, frontEllips) {
			if lineStart > frontStart {
				frontEnd := lineStart - 1
				if frontEnd > frontStart && content[frontEnd-1] == '\r' {
					frontEnd--
				}
				front = normalizeCRLFBytes(content[frontStart:frontEnd])
			}
			if lineHasNL {
				body = normalizeCRLFBytes(content[next:])
			}
			return front, body, nil
		}
		if !lineHasNL {
			break
		}
		pos = next
	}
	return nil, nil, fmt.Errorf("%w: WORKFLOW.md: unterminated front matter", ErrWorkflowParse)
}

// asInt coerces a YAML scalar to an int.
func asInt(v any) (int, error) {
	switch t := v.(type) {
	case int:
		return t, nil
	case int64:
		return int(t), nil
	case float64:
		n := int(t)
		if float64(n) != t {
			return 0, fmt.Errorf("not an integer")
		}
		return n, nil
	case string:
		return strconv.Atoi(t)
	default:
		return 0, fmt.Errorf("not an integer")
	}
}

// envToken matches ${VAR}, ${VAR:-default}, and bare $VAR forms.
var envToken = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// substituteEnv rewrites environment references in every string leaf of a
// decoded front-matter tree. A missing variable without a default fails.
func substituteEnv(tree map[string]any, env EnvLookup, trackerSecrets []string) error {
	if env == nil {
		env = OSEnv
	}
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch t := v.(type) {
		case string:
			return expandEnv(t, env, trackerSecrets)
		case map[string]any:
			for k, item := range t {
				replaced, err := walk(item)
				if err != nil {
					return nil, err
				}
				t[k] = replaced
			}
			return t, nil
		case []any:
			for i, item := range t {
				replaced, err := walk(item)
				if err != nil {
					return nil, err
				}
				t[i] = replaced
			}
			return t, nil
		default:
			return v, nil
		}
	}
	_, err := walk(tree)
	return err
}

// ExpandEnv resolves $VAR, ${VAR} and ${VAR:-default} in s the way WORKFLOW.md
// front matter does. An unset variable without a default is an error.
func ExpandEnv(s string, env EnvLookup) (string, error) {
	if env == nil {
		env = OSEnv
	}
	out, err := expandEnv(s, env, nil)
	if err != nil {
		return "", errors.New(strings.TrimPrefix(err.Error(), "WORKFLOW.md: "))
	}
	return out, nil
}

// expandEnv performs $VAR resolution over one string.
func expandEnv(s string, env EnvLookup, trackerSecrets []string) (string, error) {
	if strings.IndexByte(s, '$') < 0 {
		return s, nil
	}
	matches := envToken.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}
	var missing []string
	var blocked []string
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, idx := range matches {
		b.WriteString(s[last:idx[0]])
		last = idx[1]
		var name, def string
		hasDef := false
		if idx[2] >= 0 {
			name = s[idx[2]:idx[3]]
			if idx[4] >= 0 {
				hasDef = true
				if idx[6] >= 0 {
					def = s[idx[6]:idx[7]]
				}
			}
		} else if idx[8] >= 0 {
			name = s[idx[8]:idx[9]]
		}
		if slices.Contains(trackerSecrets, name) {
			blocked = append(blocked, name)
			b.WriteString(s[idx[0]:idx[1]])
			continue
		}
		if val, ok := env(name); ok {
			b.WriteString(val)
			continue
		}
		if hasDef {
			b.WriteString(def) // ${VAR:-default}
			continue
		}
		missing = append(missing, name)
		b.WriteString(s[idx[0]:idx[1]])
	}
	b.WriteString(s[last:])
	if len(blocked) > 0 {
		return "", fmt.Errorf("WORKFLOW.md: tracker credentials must be read from the adapter environment, not interpolated: %s", strings.Join(blocked, ", "))
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("WORKFLOW.md: unset environment variable %q without default", strings.Join(missing, ", "))
	}
	return b.String(), nil
}

// hashContent returns the hex sha256 of the file content, used as the
// workflow revision.
func hashContent(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// templateToken matches {{ ... }} substitution sites, optionally with a
// filter: {{ issue | trim }}.
var templateToken = regexp.MustCompile(`\{\{([^{}]*)\}\}`)

// filters is the closed set of supported template filters.
var filters = map[string]func(string) string{
	"trim":  strings.TrimSpace,
	"upper": strings.ToUpper,
	"lower": strings.ToLower,
}

// render expands a template strictly: every {{ name }} or
// {{ name | filter }} token must reference a known variable and a known
// filter. Dot notation (e.g. {{ issue.identifier }}) traverses nested maps.
// An unknown variable or filter is a hard error — rendering never silently
// produces empty output.
func render(tpl string, vars map[string]any) (string, error) {
	if !strings.Contains(tpl, "{{") {
		return tpl, nil
	}
	var b strings.Builder
	b.Grow(len(tpl))
	for {
		loc := templateToken.FindStringSubmatchIndex(tpl)
		if loc == nil {
			b.WriteString(tpl)
			return b.String(), nil
		}
		b.WriteString(tpl[:loc[0]])
		token := strings.TrimSpace(tpl[loc[2]:loc[3]])
		if token == "" {
			return "", fmt.Errorf("render: empty template variable")
		}
		name, filter := token, ""
		if before, after, found := strings.Cut(token, "|"); found {
			name = strings.TrimSpace(before)
			filter = strings.TrimSpace(after)
		}
		val, err := resolveVar(vars, name)
		if err != nil {
			return "", fmt.Errorf("render: %w", err)
		}
		s := fmt.Sprint(val)
		if filter != "" {
			fn, ok := filters[filter]
			if !ok {
				return "", fmt.Errorf("render: unknown template filter %q", filter)
			}
			s = fn(s)
		}
		b.WriteString(s)
		tpl = tpl[loc[1]:]
	}
}

// resolveVar looks up a dotted variable name in a nested map. If the path
// has one part and resolves to a map containing a key equal to that part,
// the key's value is returned — this lets {{ issue }} render the issue title
// while {{ issue.identifier }} traverses normally.
func resolveVar(vars map[string]any, name string) (any, error) {
	var current any = vars
	rest := name
	for {
		part, after, hasMore := strings.Cut(rest, ".")
		m, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unknown template variable %q", name)
		}
		current, ok = m[part]
		if !ok {
			return nil, fmt.Errorf("unknown template variable %q", name)
		}
		if !hasMore {
			// Bare variable name that resolved to a map: if the map has a key
			// matching the variable's root name, treat that as the string value
			// for backward compatibility (e.g. {{ issue }} == {{ issue.issue }}).
			if inner, ok := current.(map[string]any); ok {
				if self, ok := inner[part]; ok {
					return self, nil
				}
			}
			return current, nil
		}
		rest = after
	}
}

// RenderPrompt renders the WORKFLOW.md body over the spec-mandated issue
// object and attempt count. Templates can access fields such as
// {{ issue.id }}, {{ issue.identifier }}, and {{ issue.title }}. For backward
// compatibility, {{ issue }} still resolves to the issue title.
func RenderPrompt(body string, issue tracker.Issue, attempt int) (string, error) {
	vars := map[string]any{
		"issue":   issueVars(issue),
		"attempt": strconv.Itoa(attempt),
	}
	return render(body, vars)
}

// issueVars builds the template-visible map for one issue. Backward
// compatibility: the bare "issue" key returns the title, matching the
// original single-variable contract.
func issueVars(issue tracker.Issue) map[string]any {
	labels := strings.Join(issue.Labels, ", ")
	blocked := ""
	if len(issue.BlockedBy) > 0 {
		parts := make([]string, 0, len(issue.BlockedBy))
		for _, b := range issue.BlockedBy {
			parts = append(parts, b.Identifier)
		}
		blocked = strings.Join(parts, ", ")
	}
	return map[string]any{
		"issue":       issue.Title,
		"id":          issue.ID,
		"identifier":  issue.Identifier,
		"title":       issue.Title,
		"description": issue.Description,
		"state":       issue.State,
		"status":      issue.Status,
		"labels":      labels,
		"blocked_by":  blocked,
		"url":         issue.URL,
		"priority":    strconv.Itoa(issue.Priority),
		"branch_name": issue.BranchName,
		"assignee_id": issue.AssigneeID,
		"created_at":  issueTime(issue.CreatedAt),
		"updated_at":  issueTime(issue.UpdatedAt),
	}
}

func issueTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// continuationTemplate is the guidance sent on the same live thread between
// turns of one attempt.
const continuationTemplate = "Issue \"{{ issue.title }}\" is still active. This is attempt {{ attempt }}.\n{{ gate_output }}\nContinue or hand off."

// ContinuationGuidance renders the between-turns continuation message: the
// issue title, the attempt number, the last gate output when present, and
// the continue-or-hand-off instruction.
func ContinuationGuidance(issue tracker.Issue, attempt int, lastGateOutput string) (string, error) {
	gate := "No gate output yet."
	if lastGateOutput != "" {
		gate = "Last gate output:\n" + lastGateOutput
	}
	return render(continuationTemplate, map[string]any{
		"issue":       issueVars(issue),
		"attempt":     strconv.Itoa(attempt),
		"gate_output": gate,
	})
}

// Loader reads WORKFLOW.md from disk and keeps the last-good parsed copy.
// Reloads apply to the next claim; an invalid reload is logged and the
// last-good workflow keeps being served — the loader never crashes the
// daemon on a bad edit.
type Loader struct {
	path string
	env  EnvLookup
	log  *slog.Logger
	// layered merges WORKFLOW.local.md front matter over the file.
	layered bool

	reloadMu sync.Mutex
	validate func(*Workflow) error
	mu       sync.RWMutex
	wf       *Workflow
}

// NewLoader loads the initial WORKFLOW.md at path exactly as written, the
// Symphony profile's contract. An invalid initial file is an error: there is
// no last-good copy to fall back to.
func NewLoader(path string, env EnvLookup, log *slog.Logger) (*Loader, error) {
	return newLoader(path, env, log, false)
}

// NewLayeredLoader is NewLoader with the untracked WORKFLOW.local.md beside
// path merged over it (see ReadWorkflow). Edits to either file reload.
func NewLayeredLoader(path string, env EnvLookup, log *slog.Logger) (*Loader, error) {
	return newLoader(path, env, log, true)
}

func newLoader(path string, env EnvLookup, log *slog.Logger, layered bool) (*Loader, error) {
	if log == nil {
		log = slog.Default()
	}
	l := &Loader{path: path, env: env, log: log, layered: layered}
	content, err := l.read()
	if err != nil {
		return nil, err
	}
	wf, err := ParseWorkflow(content, env)
	if err != nil {
		return nil, err
	}
	l.wf = wf
	return l, nil
}

// read returns the workflow content this loader parses.
func (l *Loader) read() ([]byte, error) {
	if l.layered {
		return ReadWorkflow(l.path)
	}
	content, err := os.ReadFile(l.path) // #nosec G304 -- path is operator configuration
	if err != nil {
		return nil, fmt.Errorf("%w: read workflow: %w", ErrMissingWorkflowFile, err)
	}
	return content, nil
}

// Current returns the last-good workflow. The result is treated as
// immutable by callers.
func (l *Loader) Current() *Workflow {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.wf
}

// SetValidator installs a check applied before any workflow revision is
// published. The currently loaded revision must pass the same check.
func (l *Loader) SetValidator(validate func(*Workflow) error) error {
	l.reloadMu.Lock()
	defer l.reloadMu.Unlock()
	if validate != nil {
		if err := validate(l.Current()); err != nil {
			return err
		}
	}
	l.validate = validate
	return nil
}

// Reload re-reads the file. On an invalid file it logs, keeps the last-good
// copy, and returns the parse error so callers can surface it; on success
// the new revision applies from the next claim.
func (l *Loader) Reload() error {
	l.reloadMu.Lock()
	defer l.reloadMu.Unlock()
	content, err := l.read()
	if err != nil {
		l.log.Error("workflow reload failed, keeping last-good", "error", err)
		return err
	}
	wf, err := ParseWorkflow(content, l.env)
	if err != nil {
		l.log.Error("workflow reload rejected, keeping last-good", "error", err)
		return err
	}
	if l.validate != nil {
		if err := l.validate(wf); err != nil {
			l.log.Error("workflow settings rejected, keeping last-good", "error", err)
			return err
		}
	}
	l.mu.Lock()
	changed := l.wf.Revision != wf.Revision
	l.wf = wf
	l.mu.Unlock()
	if changed {
		l.log.Info("workflow reloaded", "revision", wf.Revision)
	}
	return nil
}

// watchTarget also watches the directory of the file behind a symlinked
// workflow, where an edit leaves the link itself untouched. It returns that
// file's name, or "" when the workflow is not a link that resolves.
func (l *Loader) watchTarget(watcher *fsnotify.Watcher) string {
	info, err := os.Lstat(l.path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	target, err := filepath.EvalSymlinks(l.path)
	if err != nil {
		return ""
	}
	if err := watcher.Add(filepath.Dir(target)); err != nil {
		l.log.Warn("cannot watch the file behind the workflow link", "path", target, "error", err)
	}
	return filepath.Base(target)
}

// watches reports whether ev can change this loader's workflow. target is the
// file name behind a linked workflow, or "".
func (l *Loader) watches(ev fsnotify.Event, target string) bool {
	const edits = fsnotify.Write | fsnotify.Create | fsnotify.Rename | fsnotify.Remove
	name := filepath.Base(ev.Name)
	if l.layered && name == filepath.Base(LocalWorkflowPath(l.path)) {
		// Its permissions decide whether it is accepted.
		return ev.Op&(edits|fsnotify.Chmod) != 0
	}
	return ev.Op&edits != 0 && (name == filepath.Base(l.path) || (target != "" && name == target))
}

// Watch polls the workflow directory for changes to the configured file and
// reloads (debounced). It blocks until ctx is done or the watcher fails.
func (l *Loader) Watch(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("watch workflow: %w", err)
	}
	defer func() { _ = watcher.Close() }()
	dir := filepath.Dir(l.path)
	if err := watcher.Add(dir); err != nil {
		return fmt.Errorf("watch %s: %w", dir, err)
	}
	target := l.watchTarget(watcher)
	// The file may have changed between the initial load and the watch above
	// (startup recovery sits in between); Reload logs its own failures.
	_ = l.Reload()
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	pending := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			l.log.Warn("workflow watcher error", "error", err)
		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			if !l.watches(ev, target) {
				continue
			}
			if !pending {
				debounce.Reset(100 * time.Millisecond)
				pending = true
			}
		case <-debounce.C:
			pending = false
			// The link may point elsewhere now. Watch the new target before
			// reading it, so that no edit falls in between.
			target = l.watchTarget(watcher)
			_ = l.Reload()
		}
	}
}
