package symphony

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestRenderPromptIssueProviderMetadata(t *testing.T) {
	issue := tracker.Issue{
		ID: "work-1", Title: "title", BranchName: "fix-123", AssigneeID: "person-1",
		CreatedAt: time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC),
		NativeRef: map[string]json.RawMessage{"ticket_id": json.RawMessage(`"id-2"`)},
	}
	got, err := RenderPrompt("{{ issue.id }} {{ issue.branch_name }} {{ issue.assignee_id }} {{ issue.created_at }} [{{ issue.updated_at }}]", issue, 1)
	if err != nil || got != "work-1 fix-123 person-1 2026-12-06T12:00:00Z []" {
		t.Errorf("render = %q, %v", got, err)
	}
	if _, err := RenderPrompt("{{ issue.native_ref }}", issue, 1); err == nil {
		t.Error("prompt renderer exposed internal provider references")
	}
}
