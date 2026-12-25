// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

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
// disabled. Each render owns its engine.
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

func renderLiquid(body string, bindings liquid.Bindings) (string, error) {
	tmpl, parseErr := newLiquidEngine().ParseString(body)
	if parseErr != nil {
		return "", fmt.Errorf("template_parse_error: %w", parseErr)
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
	for _, key := range []string{"description", "branch_name", "url", "assignee_id", "created_at", "updated_at"} {
		if fields[key] == "" {
			fields[key] = nil
		}
	}
	fields["state"] = string(issue.State)
	fields["status"] = string(issue.Status)
	fields["dispatchable"] = issue.Dispatchable
	fields["labels"] = append([]string{}, issue.Labels...)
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
		for key, encoded := range issue.NativeRef {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			decoder.UseNumber()
			if !json.Valid(encoded) || decoder.Decode(&value) != nil {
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
