package symphony

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

var secretEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func trackerSecretNames(raw map[string]any) ([]string, error) {
	tracker, _ := raw["tracker"].(map[string]any)
	provider, _ := tracker["provider"].(map[string]any)
	value, present := provider["secret_env"]
	if !present {
		return nil, nil
	}
	entries, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("WORKFLOW.md: tracker.provider.secret_env must be a list of environment variable names")
	}
	names := make([]string, 0, len(entries))
	for i, entry := range entries {
		name, ok := entry.(string)
		if !ok || !secretEnvName.MatchString(name) {
			return nil, fmt.Errorf("WORKFLOW.md: tracker.provider.secret_env[%d] must be an environment variable name", i)
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("WORKFLOW.md: tracker.provider.secret_env[%d] repeats an earlier name", i)
		}
		names = append(names, name)
	}
	return names, nil
}

func workflowSettings(raw map[string]any, wf *Workflow) error {
	wf.PollInterval = 30 * time.Second
	wf.CodexCommand = "codex app-server"
	wf.CodexReadTimeout = 5 * time.Second
	wf.CodexTurnTimeout = time.Hour
	wf.CodexStallTimeout = 5 * time.Minute
	for _, key := range []string{"tracker", "polling", "workspace", "codex"} {
		value, present := raw[key]
		if !present {
			continue
		}
		fields, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("WORKFLOW.md: %s must be an object", key)
		}
		switch key {
		case "tracker":
			if err := trackerSettings(fields, wf); err != nil {
				return err
			}
		case "polling":
			if value, ok := fields["interval_ms"]; ok {
				var err error
				wf.PollInterval, err = positiveMilliseconds("polling.interval_ms", value)
				if err != nil {
					return err
				}
			}
		case "workspace":
			if value, ok := fields["root"]; ok {
				wf.WorkspaceRoot, ok = value.(string)
				if !ok || strings.TrimSpace(wf.WorkspaceRoot) == "" {
					return fmt.Errorf("WORKFLOW.md: workspace.root must be a non-empty path")
				}
			}
		case "codex":
			if err := codexSettings(fields, wf); err != nil {
				return err
			}
		}
	}
	return nil
}

func trackerSettings(fields map[string]any, wf *Workflow) error {
	if value, ok := fields["kind"]; ok {
		wf.TrackerKind, ok = value.(string)
		if !ok || strings.TrimSpace(wf.TrackerKind) == "" {
			return fmt.Errorf("WORKFLOW.md: tracker.kind must be a non-empty string")
		}
	}
	if value, ok := fields["provider"]; ok {
		wf.TrackerProvider, ok = value.(map[string]any)
		if !ok {
			return fmt.Errorf("WORKFLOW.md: tracker.provider must be an object")
		}
	}
	for key, dest := range map[string]*[]tracker.State{
		"active_states": &wf.TrackerActiveStates, "terminal_states": &wf.TrackerTerminalStates,
	} {
		if value, ok := fields[key]; ok {
			entries, ok := value.([]any)
			if !ok || len(entries) == 0 {
				return fmt.Errorf("WORKFLOW.md: tracker.%s must be a non-empty list of state names", key)
			}
			for _, item := range entries {
				state, ok := item.(string)
				if !ok || strings.TrimSpace(state) == "" {
					return fmt.Errorf("WORKFLOW.md: tracker.%s must contain non-empty state names", key)
				}
				*dest = append(*dest, tracker.State(strings.TrimSpace(state)))
			}
		}
	}
	return nil
}

func codexSettings(fields map[string]any, wf *Workflow) error {
	if value := fields["thread_sandbox"]; value != nil {
		mode, ok := value.(string)
		if !ok || strings.TrimSpace(mode) == "" {
			return fmt.Errorf("WORKFLOW.md: codex.thread_sandbox must be a non-empty string")
		}
		wf.CodexThreadSandbox = mode
	}
	for key, dst := range map[string]*json.RawMessage{
		"approval_policy": &wf.CodexApprovalPolicy, "turn_sandbox_policy": &wf.CodexTurnSandboxPolicy,
	} {
		value := fields[key]
		if value == nil {
			continue
		}
		switch typed := value.(type) {
		case string:
			if key != "approval_policy" || strings.TrimSpace(typed) == "" {
				return fmt.Errorf("WORKFLOW.md: invalid codex.%s value", key)
			}
		case map[string]any:
			if len(typed) == 0 {
				return fmt.Errorf("WORKFLOW.md: codex.%s must not be an empty object", key)
			}
		default:
			return fmt.Errorf("WORKFLOW.md: invalid codex.%s value", key)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("WORKFLOW.md: encode codex.%s: %w", key, err)
		}
		*dst = encoded
	}
	if value, ok := fields["command"]; ok {
		wf.CodexCommand, ok = value.(string)
		if !ok || strings.TrimSpace(wf.CodexCommand) == "" {
			return fmt.Errorf("WORKFLOW.md: codex.command must be a non-empty shell command")
		}
	}
	for key, dest := range map[string]*time.Duration{
		"read_timeout_ms": &wf.CodexReadTimeout, "turn_timeout_ms": &wf.CodexTurnTimeout,
	} {
		if value, ok := fields[key]; ok {
			var err error
			*dest, err = positiveMilliseconds("codex."+key, value)
			if err != nil {
				return err
			}
		}
	}
	if value, ok := fields["stall_timeout_ms"]; ok {
		ms, err := asInt(value)
		if err != nil || int64(ms) > math.MaxInt64/int64(time.Millisecond) {
			return fmt.Errorf("WORKFLOW.md: codex.stall_timeout_ms must be a supported integer")
		}
		wf.CodexStallTimeout = -1
		if ms > 0 {
			wf.CodexStallTimeout = time.Duration(ms) * time.Millisecond
		}
	}
	return nil
}
