// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/osteele/liquid"
)

// RenderSymphonyPrompt renders a native workflow prompt. The retry count is
// nil for the initial run and one-based for later runs.
func RenderSymphonyPrompt(body string, issue tracker.Issue, retry *int) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "You are working on an issue from the configured tracker.", nil
	}
	var attempt any
	if retry != nil {
		attempt = *retry
	}
	fields, err := symphonyIssueFields(issue)
	if err != nil {
		return "", err
	}
	return renderLiquid(body, liquid.Bindings{"issue": fields, "attempt": attempt})
}

// newLiquidEngine returns a strict engine with filesystem-backed template tags
// disabled.
func newLiquidEngine() *liquid.Engine {
	engine := liquid.NewEngine()
	engine.StrictVariables()
	engine.UnregisterTag("include")
	engine.UnregisterTag("render")
	for name, filter := range filters {
		engine.RegisterFilter(name, filter)
	}
	return engine
}

const maxLiquidTemplateCache = 64

var (
	sharedLiquidEngine = sync.OnceValue(newLiquidEngine)

	liquidTemplateCacheMu sync.RWMutex
	liquidTemplateCache   = make(map[string]*liquid.Template)
	// liquidTemplateCacheOrder records insertion order so eviction drops
	// the oldest entry instead of clearing the whole cache.
	liquidTemplateCacheOrder []string

	nullableIssueKeys = [...]string{
		"description", "branch_name", "url", "assignee_id", "created_at", "updated_at",
	}
)

func parseLiquid(body string) (*liquid.Template, error) {
	liquidTemplateCacheMu.RLock()
	tmpl, ok := liquidTemplateCache[body]
	liquidTemplateCacheMu.RUnlock()
	if ok {
		return tmpl, nil
	}
	parsed, parseErr := sharedLiquidEngine().ParseString(body)
	if parseErr != nil {
		return nil, fmt.Errorf("template_parse_error: %w", parseErr)
	}
	liquidTemplateCacheMu.Lock()
	if _, ok := liquidTemplateCache[body]; !ok {
		for len(liquidTemplateCache) >= maxLiquidTemplateCache {
			delete(liquidTemplateCache, liquidTemplateCacheOrder[0])
			liquidTemplateCacheOrder = liquidTemplateCacheOrder[1:]
		}
		liquidTemplateCache[body] = parsed
		liquidTemplateCacheOrder = append(liquidTemplateCacheOrder, body)
	}
	liquidTemplateCacheMu.Unlock()
	return parsed, nil
}

// resetLiquidTemplateCache empties the template cache. Tests only.
func resetLiquidTemplateCache() {
	liquidTemplateCacheMu.Lock()
	clear(liquidTemplateCache)
	liquidTemplateCacheOrder = nil
	liquidTemplateCacheMu.Unlock()
}

func renderLiquid(body string, bindings liquid.Bindings) (string, error) {
	tmpl, err := parseLiquid(body)
	if err != nil {
		return "", err
	}
	out, renderErr := tmpl.RenderString(bindings)
	if renderErr != nil {
		return "", fmt.Errorf("template_render_error: %w", renderErr)
	}
	return out, nil
}

// A named map keeps native field access and legacy bare {{ issue }} output.
type symphonyIssue map[string]any

func (i symphonyIssue) String() string {
	title, _ := i["title"].(string)
	return title
}

func symphonyIssueFields(issue tracker.Issue) (symphonyIssue, error) {
	fields := symphonyIssue(issueVars(issue))
	for _, key := range nullableIssueKeys {
		if fields[key] == "" {
			fields[key] = nil
		}
	}
	fields["state"] = string(issue.State)
	fields["status"] = string(issue.Status)
	fields["dispatchable"] = issue.Dispatchable
	labels := []string{}
	if len(issue.Labels) > 0 {
		labels = make([]string, len(issue.Labels))
		copy(labels, issue.Labels)
	}
	fields["labels"] = labels
	fields["priority"] = nil
	if issue.Priority != 0 {
		fields["priority"] = issue.Priority
	}
	blockers := make([]map[string]any, 0, len(issue.BlockedBy))
	for _, blocker := range issue.BlockedBy {
		blockers = append(blockers, map[string]any{
			"id": nullableString(blocker.ID), "identifier": nullableString(blocker.Identifier),
			"state": nullableString(string(blocker.State)),
		})
	}
	fields["blocked_by"] = blockers
	fields["native_ref"] = nil
	if issue.NativeRef != nil {
		ref := make(map[string]any, len(issue.NativeRef))
		var reader bytes.Reader
		for key, encoded := range issue.NativeRef {
			reader.Reset(encoded)
			decoder := json.NewDecoder(&reader)
			decoder.UseNumber()
			var value any
			if err := decoder.Decode(&value); err != nil {
				return nil, fmt.Errorf("template_render_error: invalid normalized native_ref")
			}
			var trailing any
			if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("template_render_error: invalid normalized native_ref")
			}
			ref[key] = value
		}
		fields["native_ref"] = ref
	}
	return fields, nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
