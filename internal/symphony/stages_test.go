package symphony

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestParseWorkflowRejectsInvalidStageGraphs(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		front string
		is    error
		want  string
	}{
		"self cycle":          {"stages: [{id: a, depends_on: [a]}]", ErrStageCycle, "a -> a"},
		"two-node cycle":      {"stages: [{id: a, depends_on: [b]}, {id: b, depends_on: [a]}]", ErrStageCycle, "a -> b -> a"},
		"three-node cycle":    {"stages: [{id: a, depends_on: [c]}, {id: b, depends_on: [a]}, {id: c, depends_on: [b]}]", ErrStageCycle, "a -> c -> b -> a"},
		"cycle past a root":   {"stages: [{id: root}, {id: x, depends_on: [root, y]}, {id: y, depends_on: [x]}]", ErrStageCycle, "x -> y -> x"},
		"behind a cycle":      {"stages: [{id: last, depends_on: [a]}, {id: a, depends_on: [b]}, {id: b, depends_on: [a]}]", ErrStageCycle, ": a -> b -> a"},
		"missing dependency":  {"stages: [{id: a, depends_on: [ghost]}]", ErrStageDependency, `"a" depends on "ghost"`},
		"repeated dependency": {"stages: [{id: a}, {id: b, depends_on: [a, a]}]", ErrStageDependency, "more than once"},
		"duplicate id":        {"stages: [{id: a}, {id: a}]", ErrStageID, `"a": used by more than one`},
		"missing id":          {"stages: [{prompt: hi}]", ErrStageID, "stage 1 has no id"},
		"empty id":            {`stages: [{id: a}, {id: ""}]`, ErrStageID, "stage 2 has no id"},
		"blank id":            {`stages: [{id: "  "}]`, ErrStageID, ""},
		"id with a dot":       {"stages: [{id: a.b}]", ErrStageID, `"a.b"`},
		"numeric id":          {"stages: [{id: 7}]", ErrStageID, "must be a string"},
		"dag alias":           {"dag: [{id: a, depends_on: [a]}]", ErrStageCycle, "dag"},
		"dag block":           {"dag: {stages: [{id: a, depends_on: [a]}]}", ErrStageCycle, "dag.stages"},
		"both spellings":      {"stages: [{id: a}]\ndag: [{id: a}]", nil, "not both"},
		"dag block key":       {"dag: {nodes: [{id: a}]}", nil, `"dag.nodes"`},
		"empty dag block":     {"dag: {}", nil, "dag.stages is required"},
		"empty list":          {"stages: []", nil, "non-empty list"},
		"not a list":          {"stages: {a: {}}", nil, "non-empty list"},
		"not a mapping":       {"stages: [a]", nil, "stages[0] must be a mapping"},
		"unknown key":         {"stages: [{id: a, needs: [b]}]", nil, `unknown key "needs"`},
		"scalar depends_on":   {"stages: [{id: a}, {id: b, depends_on: a}]", nil, "depends_on must be a list"},
		"bad harness":         {"stages: [{id: a, harness: claude/}]", nil, "harness must be"},
		"bad parallel":        {"stages: [{id: a, parallel: 2}]", nil, "parallel must be true or false"},
		"bad when":            {"stages: [{id: a, when: true}]", nil, "when must be a shell command"},
		"bad gates":           {"stages: [{id: a, gates: [x]}]", nil, "gates must be a mapping"},
		"bad template":        {`stages: [{id: a, prompt: "{% nope %}"}]`, nil, "template_parse_error"},
		"unrelated upstream":  {`stages: [{id: a}, {id: b, prompt: "{{ upstream.a.summary }}"}]`, ErrStageDependency, "upstream.a"},
		"indirect upstream":   {`stages: [{id: a}, {id: b, depends_on: [a]}, {id: c, depends_on: [b], prompt: "{{ upstream.a.summary }}"}]`, ErrStageDependency, "upstream.a"},
		"unrelated stage":     {`stages: [{id: a}, {id: b, prompt: "{% if stages.a %}x{% endif %}"}]`, ErrStageDependency, "stages.a"},
		"unset harness var":   {"stages: [{id: a, harness: $NOPE}]", nil, "unset environment variable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseWorkflow([]byte("---\n"+tc.front+"\n---\nshared"), fixedEnv(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("error = %v, want %v containing %q", err, tc.is, tc.want)
			}
		})
	}
	if _, err := ParseWorkflow([]byte("---\nstages: [{id: a}]\n---\n \n"), fixedEnv(nil)); err == nil || !strings.Contains(err.Error(), "prompt is required") {
		t.Errorf("stage without any prompt: %v", err)
	}
	many := strings.Repeat("- {id: a}\n", maxStages+1)
	if _, err := ParseWorkflow([]byte("---\nstages:\n"+many+"---\nx"), fixedEnv(nil)); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Errorf("oversized graph: %v", err)
	}
}

func TestParseWorkflowDecodesStages(t *testing.T) {
	t.Parallel()
	const list = `
  - id: plan
    prompt: 'cost is $5 in $HOME: {{ issue.title }}'
  - id: build-api
    depends_on: [plan]
    harness: ${H}/vendor/model
    parallel: true
    when: test -n "$HOME"
    prompt: "{{ upstream.plan.summary }}"
    gates: {checks: [{type: shell, command: 'test -n "$LAMBE_ISSUE_ID"'}]}
`
	want := []Stage{
		{ID: "plan", Prompt: "cost is $5 in $HOME: {{ issue.title }}"},
		{
			ID: "build-api", DependsOn: []string{"plan"}, Harness: HarnessChoice{Name: "pi", Model: "vendor/model"}, Parallel: true,
			When:   `test -n "$HOME"`,
			Prompt: "{{ upstream.plan.summary }}",
			Gates:  map[string]any{"checks": []any{map[string]any{"type": "shell", "command": `test -n "$LAMBE_ISSUE_ID"`}}},
		},
	}
	for name, front := range map[string]string{
		"stages": "stages:" + list, "dag": "dag:" + list,
		"dag block": "dag:\n  stages:" + strings.ReplaceAll(list, "\n  ", "\n    "),
	} {
		wf, err := ParseWorkflow([]byte("---\n"+front+"---\nshared"), fixedEnv(map[string]string{"H": "pi"}))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(wf.Stages, want) {
			t.Errorf("%s = %+v\nwant %+v", name, wf.Stages, want)
		}
		if len(wf.Extensions) != 0 {
			t.Errorf("%s leaked into extensions: %v", name, wf.Extensions)
		}
	}
}

// A workflow without a graph parses to exactly what it did before stages
// existed, including one whose keys are present but empty.
func TestWorkflowWithoutStagesIsUnchanged(t *testing.T) {
	t.Parallel()
	template, err := os.ReadFile("../../WORKFLOW.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{string(template), "just a prompt", "---\nstages:\ndag:\n---\nx"} {
		wf, err := ParseWorkflow([]byte(content), fixedEnv(nil))
		if err != nil {
			t.Fatal(err)
		}
		if wf.Stages != nil {
			t.Errorf("%q: stages = %v", content, wf.Stages)
		}
	}
}

func TestStageOrderIsTopologicalAndKeepsDeclarationOrder(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stages []Stage
		want   []string
	}{
		"none":        {nil, []string{}},
		"independent": {[]Stage{{ID: "z"}, {ID: "a"}, {ID: "m"}}, []string{"z", "a", "m"}},
		"reversed":    {[]Stage{{ID: "c", DependsOn: []string{"b"}}, {ID: "b", DependsOn: []string{"a"}}, {ID: "a"}}, []string{"a", "b", "c"}},
		"diamond": {[]Stage{
			{ID: "ship", DependsOn: []string{"test", "lint"}},
			{ID: "test", DependsOn: []string{"plan"}},
			{ID: "lint", DependsOn: []string{"plan"}},
			{ID: "plan"},
		}, []string{"plan", "test", "lint", "ship"}},
		"multi-layer declaration priority": {[]Stage{
			{ID: "s5", DependsOn: []string{"s3", "s4"}},
			{ID: "s2", DependsOn: []string{"s1"}},
			{ID: "s4", DependsOn: []string{"s2"}},
			{ID: "s3", DependsOn: []string{"s1"}},
			{ID: "s1"},
		}, []string{"s1", "s2", "s4", "s3", "s5"}},
	} {
		got, err := StageOrder(tc.stages)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestRenderStagePrompt(t *testing.T) {
	t.Parallel()
	stage := Stage{
		ID: "ship", DependsOn: []string{"lint", "test"},
		Prompt: "{% for s in upstream %}[{{ s.id }} {{ s.status }}: {{ s.output }}]{% endfor %} {{ stages.plan.summary }} {{ stage.id }} {{ attempt }}",
	}
	plan, lint, test := completedStage{"plan", "the plan"}, completedStage{"lint", "clean {{ issue }}"}, completedStage{"test", "42 pass"}
	// Repeated, because iterating a plain map would only sometimes be in order.
	for range 20 {
		got, err := renderStagePrompt("Rules for {{ issue }}.\n", stage, tracker.Issue{Title: "T"}, 3,
			[]completedStage{lint, test}, []completedStage{plan, lint, test})
		want := "Rules for T.\n\n[lint completed: clean {{ issue }}][test completed: 42 pass] the plan ship 3"
		if err != nil || got != want {
			t.Fatalf("prompt = %q, %v\nwant     %q", got, err, want)
		}
	}
	stage.Prompt = "{{ upstream['nope'].summary }}"
	if got, err := renderStagePrompt("", stage, tracker.Issue{}, 1, []completedStage{lint}, nil); err == nil {
		t.Errorf("unknown upstream rendered as %q", got)
	}
	long := completedStage{"lint", strings.Repeat("é", maxStageSummary)}
	stage.Prompt = "{{ upstream.lint.summary }}"
	got, err := renderStagePrompt("", stage, tracker.Issue{}, 1, []completedStage{long}, nil)
	if err != nil || len(got) > maxStageSummary+len(truncatedMark) || !strings.HasSuffix(got, "é"+truncatedMark) {
		t.Errorf("summary has %d bytes, ends %q, %v", len(got), got[len(got)-20:], err)
	}
}

// The example in the reference must load and render as documented.
func TestReferenceStageExample(t *testing.T) {
	doc, err := os.ReadFile("../../docs/REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n## Multi-stage workflows\n")
	_, example, _ := strings.Cut(section, "```markdown\n")
	example, _, found := strings.Cut(example, "```\n")
	if !found {
		t.Fatal("no example in the Multi-stage workflows section")
	}
	wf, err := ParseWorkflow([]byte(example), OSEnv)
	if err != nil {
		t.Fatal(err)
	}
	order, err := StageOrder(wf.Stages)
	if want := []string{"plan", "build", "review", "docs", "ship"}; err != nil || !slices.Equal(order, want) {
		t.Fatalf("order = %q, %v; want %q", order, err, want)
	}
	done := []completedStage{{id: "review", output: "two findings"}, {id: "docs", output: "updated"}}
	prompt, err := renderStagePrompt(wf.PromptBody, wf.Stages[4], tracker.Issue{ID: "x-1", Title: "Fix it"}, 1, done, done)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Fix it", "## review\ntwo findings", "## docs\nupdated"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}
