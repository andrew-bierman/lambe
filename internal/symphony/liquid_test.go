// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestRenderSymphonyPrompt(t *testing.T) {
	t.Parallel()
	issue := tracker.Issue{
		ID: "opaque-1", Identifier: "WORK-1", Title: "Build the feature",
		State: "Todo", Priority: 2, Dispatchable: true,
		Labels: []string{"urgent", "infra"},
		BlockedBy: []tracker.BlockerRef{
			{ID: "opaque-2", Identifier: "WORK-2", State: "Done"},
			{Identifier: "WORK-3"},
		},
		NativeRef: map[string]json.RawMessage{"ticket": json.RawMessage(`{"key":"PROJECT-1","opaque":9007199254740993}`)},
	}
	retry := 2
	for _, tc := range []struct {
		name, template, want, errorClass string
		retry                            *int
	}{
		{name: "initial", template: "{% if attempt == nil %}first{% else %}retry{% endif %} [{{ attempt }}]", want: "first []"},
		{name: "retry", template: "{% if attempt > 1 %}retry {{ attempt }}{% endif %}", want: "retry 2", retry: &retry},
		{name: "collections", template: "{% for label in issue.labels %}{{ label | upcase }} {% endfor %}{% for blocker in issue.blocked_by %}{{ blocker.identifier }}:{{ blocker.state }} {% endfor %}{{ issue.native_ref.ticket.key }}", want: "URGENT INFRA WORK-2:Done WORK-3: PROJECT-1"},
		{name: "opaque numeric provider reference", template: "{{ issue.native_ref.ticket.opaque }}", want: "9007199254740993"},
		{name: "typed normalized values", template: "{% if issue.dispatchable and issue.priority < 3 and issue.state == 'Todo' and issue.created_at == nil %}ready{% endif %}", want: "ready"},
		{name: "legacy aliases", template: "{{ issue | upper }} [{{ issue }}]", want: "BUILD THE FEATURE [Build the feature]"},
		{name: "empty fallback", template: " \n", want: "You are working on an issue from the configured tracker."},
		{name: "unknown variable", template: "{{ unexpected }}", errorClass: "template_render_error"},
		{name: "unknown nested field", template: "{{ issue.unexpected }}", errorClass: "template_render_error"},
		{name: "unknown filter", template: "{{ issue.title | unexpected }}", errorClass: "template_render_error"},
		{name: "malformed", template: "{% if issue.dispatchable %}", errorClass: "template_parse_error"},
		{name: "no file inclusion", template: "{% include 'ignored.liquid' %}", errorClass: "template_parse_error"},
		{name: "no file render", template: "{% render 'ignored.liquid' %}", errorClass: "template_parse_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := RenderSymphonyPrompt(tc.template, issue, tc.retry)
			if tc.errorClass != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorClass) {
					t.Fatalf("render error = %v, want %s", err, tc.errorClass)
				}
				return
			}
			if err != nil || out != tc.want {
				t.Fatalf("render = %q, %v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestRenderSymphonyPromptCacheConcurrentAndNativeRefValidation(t *testing.T) {
	t.Parallel()
	const tpl = "{{ issue.identifier }}:{{ attempt }}"
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			retry := n + 1
			issue := tracker.Issue{
				ID:         fmt.Sprintf("id-%d", n),
				Identifier: fmt.Sprintf("WORK-%d", n),
				Title:      "Concurrent",
				NativeRef:  map[string]json.RawMessage{"k": json.RawMessage(`  {"n": 42}  `)},
			}
			got, err := RenderSymphonyPrompt(tpl, issue, &retry)
			want := fmt.Sprintf("WORK-%d:%d", n, retry)
			if err != nil || got != want {
				errs <- fmt.Errorf("got (%q, %v), want %q", got, fmt.Sprint(err), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "   ", "{bad", "1 2", "{} []"} {
		issue := tracker.Issue{
			ID:        "id-bad",
			Title:     "Bad",
			NativeRef: map[string]json.RawMessage{"k": json.RawMessage(bad)},
		}
		if _, err := RenderSymphonyPrompt("{{ issue.title }}", issue, nil); err == nil || !strings.Contains(err.Error(), "template_render_error") {
			t.Fatalf("NativeRef %q: err = %v, want template_render_error", bad, err)
		}
	}
}

func TestTruncateStageTemplateAndEqualTrimLower(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text  string
		limit int
	}{
		{"short", 10},
		{"hello world", 5},
		{"a😀b", 3},        // cuts mid-4-byte emoji
		{"a€b", 2},        // cuts mid-3-byte rune
		{"a\xff\xffb", 3}, // trailing invalid bytes
		{"a\xffbcde", 4},  // interior invalid byte
		{"a\xff\xc3\xa9X", 4},
		{"\xff\xe2\x82\xacX", 4},
		{"hello", 0}, // zero limit
	} {
		got := truncate(tc.text, tc.limit)
		want := tc.text
		if len(tc.text) > tc.limit {
			want = strings.ToValidUTF8(tc.text[:tc.limit], "") + truncatedMark
		}
		if got != want {
			t.Errorf("truncate(%q, %d) = %q, want %q", tc.text, tc.limit, got, want)
		}
	}
	if got := stageTemplate("  body  ", ""); got != "body" {
		t.Fatalf("stageTemplate(body, empty) = %q", got)
	}
	if got := stageTemplate("", "  prompt  "); got != "prompt" {
		t.Fatalf("stageTemplate(empty, prompt) = %q", got)
	}
	if got := stageTemplate("  a ", " b  "); got != "a\n\nb" {
		t.Fatalf("stageTemplate(a, b) = %q", got)
	}
	if !equalTrimLower("  In Progress\t", "in progress") || equalTrimLower("done", "todo") {
		t.Fatalf("equalTrimLower mismatch")
	}
}
