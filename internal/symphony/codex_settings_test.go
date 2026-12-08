// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import "testing"

func TestCodexPolicySettings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, yaml, approval, thread, turn string
		wantError                          bool
	}{
		{name: "defaults", yaml: "codex: {}"},
		{name: "string approval", yaml: "codex: {approval_policy: never}", approval: `"never"`},
		{name: "valid overrides", yaml: `
codex:
  approval_policy: {granular: {rules: false, sandbox_approval: true, mcp_elicitations: false}}
  thread_sandbox: read-only
  turn_sandbox_policy: {type: readOnly, networkAccess: false}
hooks:
  before_run: null`, approval: `{"granular":{"mcp_elicitations":false,"rules":false,"sandbox_approval":true}}`, thread: "read-only", turn: `{"networkAccess":false,"type":"readOnly"}`},
		{name: "bad approval", yaml: "codex: {approval_policy: true}", wantError: true},
		{name: "bad thread sandbox", yaml: "codex: {thread_sandbox: []}", wantError: true},
		{name: "bad turn policy", yaml: "codex: {turn_sandbox_policy: read-only}", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wf, err := ParseWorkflow([]byte("---\n"+tc.yaml+"\n---\nWork on {{ issue.title }}"), nil)
			if tc.wantError {
				if err == nil {
					t.Fatal("invalid policy accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(wf.CodexApprovalPolicy) != tc.approval || wf.CodexThreadSandbox != tc.thread ||
				string(wf.CodexTurnSandboxPolicy) != tc.turn || len(wf.Hooks) != 0 {
				t.Fatalf("wrong effective settings: approval=%s thread=%s turn=%s hooks=%v",
					wf.CodexApprovalPolicy, wf.CodexThreadSandbox, wf.CodexTurnSandboxPolicy, wf.Hooks)
			}
		})
	}
}
