package gate

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

// Review gate defaults. max_cycles matches OpenFactory's TIMES = 3 build-review
// loop cap, and the contract files are read from committed HEAD so an agent
// cannot weaken its own gate mid-run.
const (
	// DefaultReviewMaxCycles is the number of failed review cycles before
	// the issue escalates to needs-human.
	DefaultReviewMaxCycles = 3
)

// DefaultReviewContractFiles is the default set of HEAD-pinned contract files
// read for a review gate.
var DefaultReviewContractFiles = []string{"REVIEW.md", "WORKFLOW.md"}

// knownReviewerHarnesses are the review backends with built-in read-only
// command resolution in BuildReviewCommand: the Codex and Claude CLIs and the
// repository's ce-code-review skill CLI. Parse-time validation uses the same
// set so a config cannot pass parsing and then fail every evaluation.
var knownReviewerHarnesses = []string{
	"ce-code-review",
	"claude",
	"codex",
}

// IsKnownReviewer reports whether name is a supported reviewer harness or
// review CLI. Review gate configs reject unknown reviewer names at parse time
// instead of failing at evaluation time.
func IsKnownReviewer(name string) bool {
	return slices.Contains(knownReviewerHarnesses, strings.ToLower(strings.TrimSpace(name)))
}

// KnownReviewers returns the supported reviewer harness names.
func KnownReviewers() []string {
	return slices.Clone(knownReviewerHarnesses)
}

// reviewKeySet lists the review-specific keys accepted in a gate table.
var reviewKeySet = []string{
	"reviewer",
	"reviewer_harness",
	"reviewer_model",
	"builder",
	"builder_harness",
	"builder_model",
	"edits",
	"max_cycles",
	"contract_files",
}

// IsReviewKey reports whether key is consumed by ParseReviewGate. Override
// decoders use it to accept review fields alongside the common gate fields.
func IsReviewKey(key string) bool {
	return slices.Contains(reviewKeySet, key)
}

// ReviewKeys returns the review-specific gate table keys.
func ReviewKeys() []string {
	return slices.Clone(reviewKeySet)
}

// ParseReviewGate parses review gate fields from a decoded gate table (TOML
// or YAML). It applies the documented defaults and validates the result.
func ParseReviewGate(values map[string]any) (Config, error) {
	cfg := Config{
		Kind:          KindReview,
		MaxCycles:     DefaultReviewMaxCycles,
		ContractFiles: slices.Clone(DefaultReviewContractFiles),
	}

	reviewer, err := parseReviewHarness(values, "reviewer")
	if err != nil {
		return Config{}, err
	}
	cfg.Reviewer = reviewer
	builder, err := parseReviewHarness(values, "builder")
	if err != nil {
		return Config{}, err
	}
	cfg.Builder = builder

	if raw, ok := values["edits"]; ok && raw != nil {
		edits, ok := raw.(bool)
		if !ok {
			return Config{}, fmt.Errorf("review gate: edits must be false (read-only), got %v", raw)
		}
		cfg.Edits = edits
	}
	if raw, ok := values["max_cycles"]; ok && raw != nil {
		cycles, err := reviewInt(raw)
		if err != nil {
			return Config{}, fmt.Errorf("review gate: max_cycles must be a positive integer, got %v", raw)
		}
		if cycles < 1 {
			return Config{}, fmt.Errorf("review gate: max_cycles must be >= 1, got %d", cycles)
		}
		cfg.MaxCycles = cycles
	}
	if raw, ok := values["contract_files"]; ok && raw != nil {
		files, err := reviewStrings(raw)
		if err != nil {
			return Config{}, fmt.Errorf("review gate: contract_files %w", err)
		}
		if len(files) == 0 {
			return Config{}, fmt.Errorf("review gate: contract_files must not be empty")
		}
		cfg.ContractFiles = files
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// parseReviewHarness decodes a reviewer or builder from either one compact
// "harness[/model]" string or a {harness, model} table. Split keys
// ("reviewer_harness" / "reviewer_model") are accepted as an alias.
func parseReviewHarness(values map[string]any, role string) (symphony.HarnessChoice, error) {
	inline := values[role]
	harnessRaw := values[role+"_harness"]
	modelRaw := values[role+"_model"]
	hasInline := inline != nil
	hasHarness := harnessRaw != nil
	hasModel := modelRaw != nil
	if hasInline && (hasHarness || hasModel) {
		return symphony.HarnessChoice{}, fmt.Errorf("review gate: set %s or %s_harness/%s_model, not both", role, role, role)
	}
	if hasInline && inline != nil {
		return parseHarnessChoice(role, inline)
	}
	harness, err := reviewString(role+"_harness", harnessRaw)
	if err != nil {
		return symphony.HarnessChoice{}, err
	}
	model, err := reviewString(role+"_model", modelRaw)
	if err != nil {
		return symphony.HarnessChoice{}, err
	}
	return normalizeHarnessChoice(role, harness, model), nil
}

// parseHarnessChoice accepts "claude/opus", "pi/vendor/model", or a mapping
// with harness/name and optional model keys.
func parseHarnessChoice(role string, raw any) (symphony.HarnessChoice, error) {
	switch value := raw.(type) {
	case string:
		harness, model := splitHarness(value)
		return normalizeHarnessChoice(role, harness, model), nil
	case map[string]any:
		var harness, model string
		for key, v := range value {
			switch key {
			case "harness", "name":
				if harness != "" {
					return symphony.HarnessChoice{}, fmt.Errorf("review gate: %s sets both harness and name", role)
				}
				s, err := reviewString(role+"."+key, v)
				if err != nil {
					return symphony.HarnessChoice{}, err
				}
				harness = s
			case "model":
				s, err := reviewString(role+".model", v)
				if err != nil {
					return symphony.HarnessChoice{}, err
				}
				model = s
			default:
				return symphony.HarnessChoice{}, fmt.Errorf("review gate: unknown key %q in %s (valid: harness, model)", key, role)
			}
		}
		return normalizeHarnessChoice(role, harness, model), nil
	default:
		return symphony.HarnessChoice{}, fmt.Errorf("review gate: %s must be a harness string or {harness, model} table", role)
	}
}

// splitHarness splits the first slash like stage harness syntax: the name ends
// at the first '/', so "pi/vendor/model" names pi with model vendor/model.
func splitHarness(text string) (string, string) {
	text = strings.TrimSpace(text)
	harness, model, _ := strings.Cut(text, "/")
	return strings.TrimSpace(harness), strings.TrimSpace(model)
}

func normalizeHarnessChoice(role, harness, model string) symphony.HarnessChoice {
	harness = strings.ToLower(strings.TrimSpace(harness))
	model = strings.TrimSpace(model)
	if harness == "" {
		return symphony.HarnessChoice{}
	}
	// A compact "harness/model" string passed through the split-key alias.
	if model == "" {
		harness, model = splitHarness(harness)
		return symphony.HarnessChoice{Name: harness, Model: model}
	}
	return symphony.HarnessChoice{Name: harness, Model: model}
}

func reviewString(key string, raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("review gate: %s must be a string", key)
	}
	return strings.TrimSpace(s), nil
}

func reviewInt(raw any) (int, error) {
	switch n := raw.(type) {
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case uint64:
		if n > uint64(^uint(0)>>1) {
			return 0, fmt.Errorf("overflow")
		}
		return int(n), nil
	case float64:
		if n != float64(int(n)) {
			return 0, fmt.Errorf("not an integer")
		}
		return int(n), nil
	case string:
		return strconv.Atoi(strings.TrimSpace(n))
	default:
		return 0, fmt.Errorf("not an integer")
	}
}

func reviewStrings(raw any) ([]string, error) {
	switch value := raw.(type) {
	case []string:
		return slices.Clone(value), nil
	case []any:
		out := make([]string, 0, len(value))
		for i, item := range value {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("entry %d must be a string", i)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be a list of strings")
	}
}

// ValidateReviewChecks validates the review-specific parameters of c.
func validateReview(c Config) error {
	if c.Reviewer.Name == "" {
		return fmt.Errorf("review gate: reviewer is required")
	}
	if !IsKnownReviewer(c.Reviewer.Name) {
		return fmt.Errorf("review gate: unknown reviewer harness %q (want one of %s)", c.Reviewer.Name, strings.Join(knownReviewerHarnesses, ", "))
	}
	if c.Builder.Name != "" && strings.EqualFold(c.Reviewer.Name, c.Builder.Name) &&
		(c.Reviewer.Model == "" || c.Builder.Model == "" || strings.EqualFold(c.Reviewer.Model, c.Builder.Model)) {
		return fmt.Errorf("review gate: reviewer %q matches builder %q: self-review is not allowed", c.Reviewer, c.Builder)
	}
	if c.Edits {
		return fmt.Errorf("review gate: edits must be false (reviewer runs read-only)")
	}
	if c.MaxCycles < 0 {
		return fmt.Errorf("review gate: max_cycles must be >= 1, got %d", c.MaxCycles)
	}
	for _, file := range c.ContractFiles {
		if err := validateContractFile(file); err != nil {
			return err
		}
	}
	return nil
}

// validateContractFile keeps contract paths repository-relative so HEAD
// resolution cannot read outside the committed tree.
func validateContractFile(file string) error {
	trimmed := strings.TrimSpace(file)
	if trimmed == "" {
		return fmt.Errorf("review gate: contract_files contains an empty path")
	}
	if trimmed != file {
		return fmt.Errorf("review gate: contract file %q has surrounding whitespace", file)
	}
	if strings.ContainsRune(file, 0) {
		return fmt.Errorf("review gate: contract file contains NUL")
	}
	if path.IsAbs(file) || strings.HasPrefix(file, "/") {
		return fmt.Errorf("review gate: contract file %q must be repository-relative", file)
	}
	cleaned := path.Clean(file)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("review gate: contract file %q escapes the repository", file)
	}
	if cleaned != file {
		return fmt.Errorf("review gate: contract file %q is not a clean repository path (want %q)", file, cleaned)
	}
	return nil
}

// ReviewMaxCycles returns the effective anti-spin cap: configured value, or
// DefaultReviewMaxCycles when unset.
func (c Config) ReviewMaxCycles() int {
	if c.MaxCycles > 0 {
		return c.MaxCycles
	}
	return DefaultReviewMaxCycles
}

// ReviewContractFiles returns the effective HEAD-pinned contract files:
// configured list, or DefaultReviewContractFiles when unset.
func (c Config) ReviewContractFiles() []string {
	if len(c.ContractFiles) > 0 {
		return slices.Clone(c.ContractFiles)
	}
	return slices.Clone(DefaultReviewContractFiles)
}
