package gate_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestReviewKindRoundTrips(t *testing.T) {
	kind, err := gate.ParseKind("review")
	if err != nil || kind != gate.KindReview {
		t.Fatalf("ParseKind(review) = %v, %v; want KindReview", kind, err)
	}
	if got := kind.String(); got != "review" {
		t.Fatalf("KindReview.String() = %q, want review", got)
	}
}

func TestParseReviewGateDefaults(t *testing.T) {
	dir := t.TempDir()
	path := writeFormula(t, dir, "review", `type = "review"
reviewer = "claude/opus"
builder = "pi/vendor/model"
`)
	spec, err := gate.ParseSpecFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := spec.Config
	if cfg.Kind != gate.KindReview {
		t.Fatalf("kind = %v, want review", cfg.Kind)
	}
	if cfg.Reviewer != (symphony.HarnessChoice{Name: "claude", Model: "opus"}) {
		t.Errorf("reviewer = %+v, want claude/opus", cfg.Reviewer)
	}
	if cfg.Builder != (symphony.HarnessChoice{Name: "pi", Model: "vendor/model"}) {
		t.Errorf("builder = %+v, want pi/vendor/model", cfg.Builder)
	}
	if cfg.Edits {
		t.Error("edits default must be false (read-only)")
	}
	if cfg.MaxCycles != 3 {
		t.Errorf("max_cycles = %d, want default 3 (constant %d)", cfg.MaxCycles, gate.DefaultReviewMaxCycles)
	}
	if want := []string{"REVIEW.md", "WORKFLOW.md"}; !slices.Equal(cfg.ContractFiles, want) {
		t.Errorf("contract_files = %v, want %v", cfg.ContractFiles, want)
	}
	if cfg.ReviewMaxCycles() != 3 || !slices.Equal(cfg.ReviewContractFiles(), []string{"REVIEW.md", "WORKFLOW.md"}) {
		t.Errorf("review accessors = %d %v", cfg.ReviewMaxCycles(), cfg.ReviewContractFiles())
	}
}

func TestParseReviewGateForms(t *testing.T) {
	tcases := []struct {
		name string
		toml string
		want gate.Config
	}{
		{
			name: "reviewer and builder tables",
			toml: `type = "review"
[gate.reviewer]
harness = "claude"
model = "sonnet"
[gate.builder]
harness = "pi"
model = "deepseek"
`,
			want: gate.Config{
				Kind:          gate.KindReview,
				Reviewer:      symphony.HarnessChoice{Name: "claude", Model: "sonnet"},
				Builder:       symphony.HarnessChoice{Name: "pi", Model: "deepseek"},
				MaxCycles:     3,
				ContractFiles: []string{"REVIEW.md", "WORKFLOW.md"},
			},
		},
		{
			name: "inline tables",
			toml: `type = "review"
reviewer = {harness = "codex", model = "gpt-5"}
builder = {harness = "claude", model = "opus"}
`,
			want: gate.Config{
				Kind:          gate.KindReview,
				Reviewer:      symphony.HarnessChoice{Name: "codex", Model: "gpt-5"},
				Builder:       symphony.HarnessChoice{Name: "claude", Model: "opus"},
				MaxCycles:     3,
				ContractFiles: []string{"REVIEW.md", "WORKFLOW.md"},
			},
		},
		{
			name: "explicit values and split harness keys",
			toml: `type = "review"
reviewer_harness = "ce-code-review"
builder_harness = "pi"
builder_model = "deepseek"
edits = false
max_cycles = 5
contract_files = ["REVIEW.md", "docs/CONTRACT.md"]
`,
			want: gate.Config{
				Kind:          gate.KindReview,
				Reviewer:      symphony.HarnessChoice{Name: "ce-code-review"},
				Builder:       symphony.HarnessChoice{Name: "pi", Model: "deepseek"},
				MaxCycles:     5,
				ContractFiles: []string{"REVIEW.md", "docs/CONTRACT.md"},
			},
		},
		{
			name: "builder omitted leaves runtime self-review check to runner",
			toml: `type = "review"
reviewer = "claude"
`,
			want: gate.Config{
				Kind:          gate.KindReview,
				Reviewer:      symphony.HarnessChoice{Name: "claude"},
				MaxCycles:     3,
				ContractFiles: []string{"REVIEW.md", "WORKFLOW.md"},
			},
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			spec, err := gate.ParseSpecFile(writeFormula(t, dir, "review", tc.toml))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spec.Config, tc.want) {
				t.Errorf("config = %+v, want %+v", spec.Config, tc.want)
			}
		})
	}
}

func TestParseReviewGateValidation(t *testing.T) {
	tcases := []struct {
		name string
		toml string
		want string
	}{
		{"missing reviewer", `type = "review"`, "reviewer is required"},
		{"unknown reviewer", "type = \"review\"\nreviewer = \"mystery\"", "unknown reviewer harness"},
		{"unsupported reviewer harness", "type = \"review\"\nreviewer = \"pi\"", "unknown reviewer harness"},
		{"self review", "type = \"review\"\nreviewer = \"claude/opus\"\nbuilder = \"claude/opus\"", "self-review is not allowed"},
		{"self review implicit model", "type = \"review\"\nreviewer = \"claude\"\nbuilder = \"claude\"", "self-review is not allowed"},
		{"self review builder model missing", "type = \"review\"\nreviewer = \"claude/opus\"\nbuilder = \"claude\"", "self-review is not allowed"},
		{"self review reviewer model missing", "type = \"review\"\nreviewer = \"claude\"\nbuilder = \"claude/opus\"", "self-review is not allowed"},
		{"edits true", "type = \"review\"\nreviewer = \"claude\"\nedits = true", "edits must be false"},
		{"invalid edits type", "type = \"review\"\nreviewer = \"claude\"\nedits = \"no\"", "edits must be false"},
		{"max cycles zero", "type = \"review\"\nreviewer = \"claude\"\nmax_cycles = 0", "max_cycles must be >= 1"},
		{"max cycles negative", "type = \"review\"\nreviewer = \"claude\"\nmax_cycles = -2", "max_cycles must be >= 1"},
		{"max cycles wrong type", "type = \"review\"\nreviewer = \"claude\"\nmax_cycles = \"three\"", "max_cycles must be a positive integer"},
		{"contract files empty", "type = \"review\"\nreviewer = \"claude\"\ncontract_files = []", "contract_files must not be empty"},
		{"contract files traversal", "type = \"review\"\nreviewer = \"claude\"\ncontract_files = [\"../REVIEW.md\"]", "escapes the repository"},
		{"contract files absolute", "type = \"review\"\nreviewer = \"claude\"\ncontract_files = [\"/REVIEW.md\"]", "repository-relative"},
		{"reviewer both forms", "type = \"review\"\nreviewer = \"claude\"\nreviewer_harness = \"pi\"", "not both"},
		{"reviewer unknown key", "type = \"review\"\nreviewer = {harness = \"claude\", vendor = \"x\"}", "unknown key"},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := gate.ParseSpecFile(writeFormula(t, dir, "review", tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseSpecFile error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestParseReviewGateAllowsSameHarnessDifferentModels(t *testing.T) {
	cfg, err := gate.ParseReviewGate(map[string]any{
		"reviewer": "claude/opus",
		"builder":  "claude/sonnet",
	})
	if err != nil {
		t.Fatalf("ParseReviewGate: %v", err)
	}
	if cfg.Reviewer != (symphony.HarnessChoice{Name: "claude", Model: "opus"}) ||
		cfg.Builder != (symphony.HarnessChoice{Name: "claude", Model: "sonnet"}) {
		t.Errorf("identities = reviewer %+v builder %+v", cfg.Reviewer, cfg.Builder)
	}
	if err := gate.CheckCrossModel(cfg.Reviewer.Name, cfg.Reviewer.Model, cfg.Builder.Name, cfg.Builder.Model); err != nil {
		t.Errorf("CheckCrossModel rejected a parser-accepted identity: %v", err)
	}
}

func TestReviewConfigAccessorsDefaultAndIndependent(t *testing.T) {
	cfg := gate.Config{Kind: gate.KindReview, Reviewer: symphony.HarnessChoice{Name: "claude"}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero MaxCycles/ContractFiles must be valid and defaulted: %v", err)
	}
	if cfg.ReviewMaxCycles() != 3 {
		t.Errorf("ReviewMaxCycles() = %d, want 3", cfg.ReviewMaxCycles())
	}
	files := cfg.ReviewContractFiles()
	files[0] = "mutated.md"
	if got := cfg.ReviewContractFiles()[0]; got != "REVIEW.md" {
		t.Errorf("ReviewContractFiles exposed shared default slice: %q", got)
	}
	bad := cfg
	bad.MaxCycles = -1
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "max_cycles") {
		t.Errorf("negative max_cycles Validate() = %v, want max_cycles error", err)
	}
}

func TestReviewGateFromWorkflowGatesChecks(t *testing.T) {
	wf, err := symphony.ParseWorkflow([]byte("---\ngates:\n  checks:\n    - type: review\n      reviewer: {harness: claude, model: opus}\n      builder: {harness: pi, model: vendor/model}\n      edits: false\n---\nDo the work.\n"), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	settings, err := overrides.FromWorkflow(wf, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.GateChecks) != 1 {
		t.Fatalf("gate checks = %d, want 1", len(settings.GateChecks))
	}
	cfg := settings.GateChecks[0].Config
	if cfg.Kind != gate.KindReview || cfg.Reviewer != (symphony.HarnessChoice{Name: "claude", Model: "opus"}) ||
		cfg.MaxCycles != 3 || !slices.Equal(cfg.ContractFiles, []string{"REVIEW.md", "WORKFLOW.md"}) || cfg.Edits {
		t.Errorf("parsed workflow review config = %+v", cfg)
	}

	bad, err := symphony.ParseWorkflow([]byte("---\ngates:\n  checks:\n    - type: review\n      reviewer: claude\n      builder: claude\n---\nbody\n"), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := overrides.FromWorkflow(bad, t.TempDir()); err == nil || !strings.Contains(err.Error(), "self-review") {
		t.Errorf("self-review workflow error = %v, want self-review", err)
	}
}
