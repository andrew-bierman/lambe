package symphony

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// A stopped or escalated run has no checkpoint, so Rearm builds one. It must
// carry the same prepared workflow as a claim, or the retried run is judged by
// the store's default gates instead of its workflow's.
func TestRearmPreparesTheWorkflow(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "body")
	f.loop.CheckpointDir = t.TempDir()
	f.loop.WorkflowRoutes = map[string]*Loader{"lane": f.loader}
	f.loop.PrepareWorkflow = func(label string, wf Workflow) (Workflow, error) {
		wf.PromptBody = "prepared for " + label
		return wf, nil
	}
	if err := f.tr.PutAttempt(t.Context(), tracker.Attempt{SessionID: "i-1", Number: 1}); err != nil {
		t.Fatal(err)
	}
	issue := tracker.Issue{ID: "i-1", Status: tracker.StatusOpen, Labels: []string{"lane"}}
	if err := f.loop.Rearm(t.Context(), issue); err != nil {
		t.Fatal(err)
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Workflow.PromptBody != "prepared for lane" {
		t.Fatalf("saved workflow = %q, want the prepared one", saved.Workflow.PromptBody)
	}
}
