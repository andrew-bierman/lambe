package symphony

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// The stage graph error classes. ParseWorkflow and StageOrder errors match
// them with errors.Is.
var (
	// ErrStageID reports a missing, malformed, or repeated stage id.
	ErrStageID = errors.New("invalid stage id")
	// ErrStageDependency reports a depends_on entry that names no other stage.
	ErrStageDependency = errors.New("invalid stage dependency")
	// ErrStageCycle reports stages that wait for each other.
	ErrStageCycle = errors.New("stage dependency cycle")
)

// Stage is one node of a multi-stage workflow graph. All stages of a run share
// the issue's claim and workspace.
type Stage struct {
	ID string `json:"id"`
	// DependsOn lists the stages that must complete before this one starts.
	DependsOn []string `json:"depends_on,omitempty"`
	// Harness replaces the run's primary harness; empty inherits it.
	Harness HarnessChoice `json:"harness,omitzero"`
	// Prompt is a Liquid template, rendered after the WORKFLOW.md body.
	Prompt string `json:"prompt,omitempty"`
	// When is a shell command, run in the workspace before the stage's agent:
	// exit 0 runs the stage and exit 1 skips it. Empty always runs it.
	When string `json:"when,omitempty"`
	// Parallel lets the stage run at the same time as other parallel stages.
	Parallel bool `json:"parallel,omitempty"`
	// Gates is the gates mapping as written. The daemon resolves it into
	// GateSpec at claim time; a stage with Gates but no GateSpec cannot pass.
	Gates map[string]any `json:"gates,omitempty"`
	// GateSpec is the gate snapshot the stage is judged by. Without one the
	// stage completes when its agent settles.
	GateSpec json.RawMessage `json:"gate_spec,omitempty"`
	// GateCheckTimeout overrides the run's gate check timeout when positive.
	GateCheckTimeout time.Duration `json:"gate_check_timeout,omitempty"`
}

func isStageIDStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isStageIDChar(c byte) bool {
	return isStageIDStart(c) || (c >= '0' && c <= '9') || c == '-'
}

// validStageID checks the accepted form of a stage id: 1..64 ASCII characters,
// starting with a letter or '_', followed by letters, digits, '-' or '_'.
func validStageID(id string) bool {
	if len(id) == 0 || len(id) > 64 || !isStageIDStart(id[0]) {
		return false
	}
	for i := 1; i < len(id); i++ {
		if !isStageIDChar(id[i]) {
			return false
		}
	}
	return true
}

// maxStages bounds a graph, so that a malformed file cannot stall the loader.
const maxStages = 100

// stageKeys lists the keys of a stage mapping, for error messages.
var stageKeys = []string{"id", "depends_on", "harness", "prompt", "gates", "parallel", "when"}

// takeStages removes the stages and dag keys from the front matter and decodes
// the graph they define. It returns nil when neither is set. Prompts and gate
// commands keep their $ references: only harness resolves them.
func takeStages(raw map[string]any, body string, env EnvLookup, trackerSecrets []string) ([]Stage, error) {
	list, dag := raw["stages"], raw["dag"]
	delete(raw, "stages")
	delete(raw, "dag")
	key := "stages"
	if dag != nil {
		if list != nil {
			return nil, errors.New("WORKFLOW.md: set stages or its alias dag, not both")
		}
		key, list = "dag", dag
		if block, ok := dag.(map[string]any); ok {
			key, list = "dag.stages", block["stages"]
			for name := range block {
				if name != "stages" {
					return nil, fmt.Errorf("WORKFLOW.md: unknown key %q (valid here: stages)", "dag."+name)
				}
			}
			if list == nil {
				return nil, errors.New("WORKFLOW.md: dag.stages is required")
			}
		}
	}
	if list == nil {
		return nil, nil
	}
	items, ok := list.([]any)
	if !ok || len(items) == 0 {
		return nil, fmt.Errorf("WORKFLOW.md: %s must be a non-empty list of stages", key)
	}
	if len(items) > maxStages {
		return nil, fmt.Errorf("WORKFLOW.md: %s has %d stages; the limit is %d", key, len(items), maxStages)
	}
	stages := make([]Stage, 0, len(items))
	for i, item := range items {
		stage, err := parseStage(fmt.Sprintf("%s[%d]", key, i), item, env, trackerSecrets)
		if err != nil {
			return nil, err
		}
		stages = append(stages, stage)
	}
	if _, err := StageOrder(stages); err != nil {
		return nil, fmt.Errorf("WORKFLOW.md: %s: %w", key, err)
	}
	for _, stage := range stages {
		if err := checkStageTemplate(stage, stages, body); err != nil {
			return nil, fmt.Errorf("WORKFLOW.md: stage %q: %w", stage.ID, err)
		}
	}
	return stages, nil
}

func parseStage(at string, item any, env EnvLookup, trackerSecrets []string) (Stage, error) {
	var stage Stage
	fields, ok := item.(map[string]any)
	if !ok {
		return stage, fmt.Errorf("WORKFLOW.md: %s must be a mapping", at)
	}
	if id, ok := fields["id"].(string); ok {
		stage.ID = id
		if id != "" {
			at = fmt.Sprintf("%s (%s)", at, id)
		}
	} else if fields["id"] != nil {
		return stage, fmt.Errorf("WORKFLOW.md: %s: %w: id must be a string, got %v", at, ErrStageID, fields["id"])
	}
	bad := func(key, want string) error {
		return fmt.Errorf("WORKFLOW.md: %s: %s must be %s", at, key, want)
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		if value == nil {
			continue // left empty: the default
		}
		switch key {
		case "id":
		case "depends_on":
			items, ok := value.([]any)
			if !ok {
				return stage, bad(key, "a list of stage ids")
			}
			for _, item := range items {
				id, ok := item.(string)
				if !ok {
					return stage, bad(key, "a list of stage ids")
				}
				stage.DependsOn = append(stage.DependsOn, id)
			}
		case "harness":
			text, ok := value.(string)
			if !ok {
				return stage, bad(key, `a string such as "claude" or "claude/opus"`)
			}
			if env == nil {
				env = OSEnv
			}
			text, err := expandEnv(text, env, trackerSecrets)
			if err != nil {
				return stage, err
			}
			// A model may contain slashes itself, a harness name does not.
			name, model, hasModel := strings.Cut(strings.TrimSpace(text), "/")
			if name == "" || (hasModel && model == "") {
				return stage, bad(key, `a string such as "claude" or "claude/opus"`)
			}
			stage.Harness = HarnessChoice{Name: name, Model: model}
		case "prompt":
			if stage.Prompt, ok = value.(string); !ok {
				return stage, bad(key, "a string")
			}
		case "when":
			if stage.When, ok = value.(string); !ok || strings.TrimSpace(stage.When) == "" {
				return stage, bad(key, "a shell command")
			}
		case "parallel":
			if stage.Parallel, ok = value.(bool); !ok {
				return stage, bad(key, "true or false")
			}
		case "gates":
			if stage.Gates, ok = value.(map[string]any); !ok || len(stage.Gates) == 0 {
				return stage, bad(key, "a mapping with dir or checks")
			}
		default:
			return stage, fmt.Errorf("WORKFLOW.md: %s: unknown key %q (valid here: %s)", at, key, strings.Join(stageKeys, ", "))
		}
	}
	return stage, nil
}

// StageOrder validates a stage graph and returns its ids in topological order:
// every stage follows all of its dependencies, and stages that do not depend on
// each other keep the order they are declared in.
func StageOrder(stages []Stage) ([]string, error) {
	if len(stages) == 0 {
		return []string{}, nil
	}
	idxByID := make(map[string]int, len(stages))
	for i, stage := range stages {
		switch _, seen := idxByID[stage.ID]; {
		case stage.ID == "":
			return nil, fmt.Errorf("%w: stage %d has no id", ErrStageID, i+1)
		case !validStageID(stage.ID):
			return nil, fmt.Errorf("%w %q: use up to 64 letters, digits, '-' and '_', starting with a letter or '_'", ErrStageID, stage.ID)
		case seen:
			return nil, fmt.Errorf("%w %q: used by more than one stage", ErrStageID, stage.ID)
		}
		idxByID[stage.ID] = i
	}
	inDegree := make([]int, len(stages))
	dependents := make([][]int, len(stages))
	for i, stage := range stages {
		for j, dep := range stage.DependsOn {
			depIdx, known := idxByID[dep]
			switch {
			case !known:
				return nil, fmt.Errorf("%w: stage %q depends on %q, which does not exist", ErrStageDependency, stage.ID, dep)
			case slices.Contains(stage.DependsOn[:j], dep):
				return nil, fmt.Errorf("%w: stage %q lists %q more than once", ErrStageDependency, stage.ID, dep)
			}
			inDegree[i]++
			dependents[depIdx] = append(dependents[depIdx], i)
		}
	}
	ready := make([]int, 0, len(stages))
	for i, deg := range inDegree {
		if deg == 0 {
			ready = pushMinIndex(ready, i)
		}
	}
	order := make([]string, 0, len(stages))
	placedIdx := make([]bool, len(stages))
	for len(ready) > 0 {
		var u int
		ready, u = popMinIndex(ready)
		placedIdx[u] = true
		order = append(order, stages[u].ID)
		for _, v := range dependents[u] {
			inDegree[v]--
			if inDegree[v] == 0 {
				ready = pushMinIndex(ready, v)
			}
		}
	}
	if len(order) < len(stages) {
		byID := make(map[string]Stage, len(stages))
		placed := make(map[string]bool, len(order))
		for i, stage := range stages {
			byID[stage.ID] = stage
			if placedIdx[i] {
				placed[stage.ID] = true
			}
		}
		return nil, fmt.Errorf("%w: %s (each depends on the next)", ErrStageCycle, strings.Join(findStageCycle(stages, byID, placed), " -> "))
	}
	return order, nil
}

func pushMinIndex(h []int, v int) []int {
	h = append(h, v)
	for i := len(h) - 1; i > 0; {
		p := (i - 1) / 2
		if h[p] <= h[i] {
			break
		}
		h[p], h[i] = h[i], h[p]
		i = p
	}
	return h
}

func popMinIndex(h []int) ([]int, int) {
	top := h[0]
	last := len(h) - 1
	h[0] = h[last]
	h = h[:last]
	for i := 0; ; {
		left := 2*i + 1
		if left >= len(h) {
			break
		}
		smallest := left
		if right := left + 1; right < len(h) && h[right] < h[left] {
			smallest = right
		}
		if h[i] <= h[smallest] {
			break
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
	return h, top
}

// findStageCycle returns one cycle among the stages that could not be placed.
// Each of those has an unplaced dependency, so following them must repeat.
func findStageCycle(stages []Stage, byID map[string]Stage, placed map[string]bool) []string {
	at := stages[slices.IndexFunc(stages, func(stage Stage) bool { return !placed[stage.ID] })]
	var path []string
	for {
		if i := slices.Index(path, at.ID); i >= 0 {
			return append(path[i:], at.ID)
		}
		path = append(path, at.ID)
		at = byID[at.DependsOn[slices.IndexFunc(at.DependsOn, func(dep string) bool { return !placed[dep] })]]
	}
}

// stageAncestors returns every stage that id depends on, directly or not.
func stageAncestors(stages []Stage, id string) map[string]bool {
	byID := make(map[string]Stage, len(stages))
	for _, stage := range stages {
		byID[stage.ID] = stage
	}
	found := make(map[string]bool, len(byID[id].DependsOn))
	pending := slices.Clone(byID[id].DependsOn)
	for head := 0; head < len(pending); head++ {
		dep := pending[head]
		if !found[dep] {
			found[dep] = true
			pending = append(pending, byID[dep].DependsOn...)
		}
	}
	return found
}

// StageSessionID names a stage's own runner session within its issue.
func StageSessionID(issueID, stage string) string {
	return issueID + "-stage-" + stage
}
