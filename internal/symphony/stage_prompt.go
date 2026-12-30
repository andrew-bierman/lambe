package symphony

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/osteele/liquid"
)

// Completed stages are quoted in later prompts and kept in the checkpoint, so
// their size is bounded.
const (
	maxStageOutput  = 64 << 10
	maxStageSummary = 2 << 10
)

// truncatedMark ends text that was cut to a limit.
const truncatedMark = "\n[truncated]"

// truncate cuts text to at most limit bytes of whole characters, plus a mark.
func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	prefix := text[:limit]
	if utf8.ValidString(prefix) {
		return prefix + truncatedMark
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(prefix[cut-1]) {
		cut--
	}
	if cut > 0 {
		if r, size := utf8.DecodeRuneInString(prefix[cut-1:]); r == utf8.RuneError && size == 1 {
			cut--
		}
	}
	if utf8.ValidString(prefix[:cut]) {
		return prefix[:cut] + truncatedMark
	}
	return strings.ToValidUTF8(prefix[:cut], "") + truncatedMark
}

// completedStage is what later prompts can read about a finished stage.
type completedStage struct{ id, output string }

// stageBinding is the template form of completed stages. It supports both
// {{ stages.ID.summary }} and {% for s in stages %}; the loop yields the stages
// themselves in topological order, where a plain map would iterate at random.
type stageBinding map[string]any

func bindStages(done []completedStage) stageBinding {
	binding := make(stageBinding, len(done))
	for i, stage := range done {
		binding[stage.id] = map[string]any{
			"id": stage.id, "status": string(stageCompleted), "index": i,
			"output": stage.output, "summary": truncate(stage.output, maxStageSummary),
		}
	}
	return binding
}

// Len is the number of stages. With Index it is the iteration interface of the
// Liquid library.
func (b stageBinding) Len() int { return len(b) }

// Index returns the stage at a position in topological order.
func (b stageBinding) Index(i int) any {
	for _, view := range b {
		if fields, ok := view.(map[string]any); ok && fields["index"] == i {
			return view
		}
	}
	return nil
}

// stageTemplate is the full template of a stage: the shared WORKFLOW.md body
// followed by the stage's own prompt.
func stageTemplate(body, prompt string) string {
	body = strings.TrimSpace(body)
	prompt = strings.TrimSpace(prompt)
	switch {
	case body == "":
		return prompt
	case prompt == "":
		return body
	default:
		return body + "\n\n" + prompt
	}
}

var (
	// liquidMarkup matches the parts of a template that Liquid evaluates.
	liquidMarkup = regexp.MustCompile(`(?s)\{\{.*?\}\}|\{%.*?%\}`)
	// stageReference matches upstream.ID and stages.ID.
	stageReference = regexp.MustCompile(`(?:^|[^\w.-])(upstream|stages)\.([A-Za-z_][A-Za-z0-9_-]*)`)
)

// checkStageTemplate rejects a stage prompt that could never render: one that
// is empty, is not valid Liquid, or names a stage it does not wait for.
func checkStageTemplate(stage Stage, stages []Stage, body string) error {
	template := stageTemplate(body, stage.Prompt)
	if template == "" {
		return errors.New("prompt is required when the WORKFLOW.md body is empty")
	}
	if _, err := parseLiquid(template); err != nil {
		return fmt.Errorf("prompt: %w", err)
	}
	if !strings.Contains(stage.Prompt, "upstream.") && !strings.Contains(stage.Prompt, "stages.") {
		return nil
	}
	var ancestors map[string]bool
	for _, markup := range liquidMarkup.FindAllString(stage.Prompt, -1) {
		for _, ref := range stageReference.FindAllStringSubmatch(markup, -1) {
			from, id := ref[1], ref[2]
			if id == "size" {
				continue
			}
			if from == "upstream" && !slices.Contains(stage.DependsOn, id) {
				return fmt.Errorf("%w: prompt uses upstream.%s, but %q is not in depends_on", ErrStageDependency, id, id)
			}
			if from == "stages" {
				if ancestors == nil {
					ancestors = stageAncestors(stages, stage.ID)
				}
				if !ancestors[id] {
					return fmt.Errorf("%w: prompt uses stages.%s, but the stage does not depend on %q", ErrStageDependency, id, id)
				}
			}
		}
	}
	return nil
}

// renderStagePrompt renders one stage's prompt. upstream holds the direct
// dependencies and ancestors every stage this one waited for; a stage it did
// not wait for is never visible, so a prompt does not depend on timing.
func renderStagePrompt(body string, stage Stage, issue tracker.Issue, attempt int, upstream, ancestors []completedStage) (string, error) {
	fields, err := symphonyIssueFields(issue)
	if err != nil {
		return "", err
	}
	return renderLiquid(stageTemplate(body, stage.Prompt), liquid.Bindings{
		"issue":    fields,
		"attempt":  attempt,
		"stage":    map[string]any{"id": stage.ID, "depends_on": append([]string{}, stage.DependsOn...)},
		"upstream": bindStages(upstream),
		"stages":   bindStages(ancestors),
	})
}
