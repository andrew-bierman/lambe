package symphony

import (
	"strings"
	"testing"
)

func TestWorkflowTrackerSecretsCannotBeInterpolated(t *testing.T) {
	t.Parallel()
	const prefix = `---
tracker:
  kind: command
  provider:
    secret_env: [QUEUE_TOKEN]
`
	const secretValue = "fixture-only-sensitive-value"
	lookup := func(name string) (string, bool) {
		return secretValue, name == "QUEUE_TOKEN"
	}
	for _, tc := range []struct {
		config string
		want   string
	}{
		{prefix + "    command: [queue-reader, --token, '$QUEUE_TOKEN']", "credentials must be read"},
		{prefix + "codex:\n  command: 'codex app-server --token=${QUEUE_TOKEN:-fallback}'", "credentials must be read"},
		{strings.Replace(prefix, "[QUEUE_TOKEN]", "QUEUE_TOKEN", 1), "must be a list"},
		{strings.Replace(prefix, "[QUEUE_TOKEN]", "['QUEUE_TOKEN=misconfigured']", 1), "must be an environment variable name"},
		{strings.Replace(prefix, "[QUEUE_TOKEN]", "[QUEUE_TOKEN, QUEUE_TOKEN]", 1), "repeats an earlier name"},
	} {
		wf, err := ParseWorkflow([]byte(strings.TrimRight(tc.config, "\n")+"\n---\nRun."), lookup)
		if wf != nil || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secretValue) {
			t.Fatalf("workflow=%+v err=%v, want validation failure matching %q", wf, err, tc.want)
		}
	}
	wf, err := ParseWorkflow([]byte(prefix+"    command: [queue-reader]\n---\nRun."), lookup)
	if err != nil || len(wf.TrackerSecretEnv) != 1 || wf.TrackerSecretEnv[0] != "QUEUE_TOKEN" {
		t.Fatalf("tracker secret declaration = %+v, %v", wf, err)
	}
}
