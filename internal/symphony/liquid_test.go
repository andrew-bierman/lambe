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

func TestLiquidTemplateCacheEvictsOldestAndReusesHits(t *testing.T) {
	// Not parallel: it resets the shared cache.
	resetLiquidTemplateCache()
	defer resetLiquidTemplateCache()
	first, err := parseLiquid("first {{ issue.title }}")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := parseLiquid("first {{ issue.title }}"); err != nil || again != first {
		t.Fatalf("cache hit = %p, %v; want %p", again, err, first)
	}
	// Fill past the cap with distinct templates; the first must go.
	for i := range maxLiquidTemplateCache {
		if _, err := parseLiquid(fmt.Sprintf("t%d {{ issue.title }}", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := liquidTemplateCache["first {{ issue.title }}"]; ok {
		t.Fatal("oldest template was not evicted")
	}
	if _, ok := liquidTemplateCache["t0 {{ issue.title }}"]; !ok {
		t.Fatal("newest templates should survive eviction")
	}
	reparsed, err := parseLiquid("first {{ issue.title }}")
	if err != nil || reparsed == first {
		t.Fatalf("evicted template re-parse = %p, %v; want a fresh template", reparsed, err)
	}
	if again, err := parseLiquid("first {{ issue.title }}"); err != nil || again != reparsed {
		t.Fatalf("re-cached hit = %p, %v; want %p", again, err, reparsed)
	}
}

func TestLiquidTemplateCacheConcurrentDistinct(t *testing.T) {
	t.Parallel()
	const n = maxLiquidTemplateCache + 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			for range 4 {
				if _, err := parseLiquid(fmt.Sprintf("distinct-%d {{ issue.title }}", k)); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	liquidTemplateCacheMu.RLock()
	size := len(liquidTemplateCache)
	liquidTemplateCacheMu.RUnlock()
	if size > maxLiquidTemplateCache {
		t.Fatalf("cache size %d exceeds cap %d", size, maxLiquidTemplateCache)
	}
}
