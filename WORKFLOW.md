---
# lambe WORKFLOW.md template.
#
# Front matter configures the supervisor for one responsibility; the body is
# the agent prompt, rendered with strict templating over {issue, attempt}.
# String values support $VAR, ${VAR}, and ${VAR:-default} environment
# resolution; a variable that is unset without a default is a load error.
#
# This file hot-reloads: a valid edit applies from the next claim; an
# invalid edit is logged and the last-good copy keeps serving. In-flight
# runs always finish under the revision they claimed.
#
# Optional, for everyone who uses this file (docs/OVERRIDES.md):
#   harness: claude
#   fallback_harness: [agy, pi]   # tried in order at a provider limit
#
# Optional: `stages` splits the work into dependent agents
# (docs/REFERENCE.md, "Multi-stage workflows").
hooks:
  timeout_ms: 60000
  # Runs once, only when the workspace directory is first created.
  # Failure is fatal to creation; creation is retried on a later tick.
  after_create: "git init -q . || true"
  # Runs before each attempt. Failure aborts the attempt.
  before_run: "echo workspace ready"
  # Runs after every attempt, including timeouts and cancellations.
  # Failures are logged and ignored.
  after_run: "echo attempt finished"
  # Runs before workspace deletion. Failures are ignored; cleanup proceeds.
  before_remove: "echo workspace removed"
max_turns: 20
#
# Native review completion gate (docs/REFERENCE.md, "Review gate").
# A review gate spawns a fresh, read-only reviewer session on a different
# harness/model than the builder. Review instructions are read from committed
# HEAD (`REVIEW.md` and `WORKFLOW.md` by default), never the working tree, so
# an agent cannot weaken its own gate mid-run. After `max_cycles` failed
# build-review loops (default 3) the issue parks in needs-human with the
# findings surfaced through the state API.
#
# gates:
#   checks:
#     - name: review
#       type: review
#       reviewer: claude/opus          # reviewer harness or harness/model; must be known
#       builder: pi/vendor/model       # builder harness or harness/model; must not match reviewer
#       edits: false                   # read-only enforcement; true is rejected
#       max_cycles: 3                  # failed cycles before NeedsHuman
#       contract_files: [REVIEW.md, WORKFLOW.md]  # repository-relative, read from HEAD
---

You are an autonomous coding agent working the issue "{{ issue }}".

This is attempt {{ attempt }}. Previous attempts, claims, and gate results
are recorded in the tracker; read them before repeating work.

Working rules:

1. Work only inside this workspace; it is your per-issue workspace.
2. Read the tracker for the issue's current state before acting.
3. Write progress to the tracker as you go.
4. When you believe the work is finished, post your final progress comment
   and stop; an external gate verifies completion.
5. If you cannot continue, hand the issue off: leave the workspace and the
   tracker in a state a human or the next attempt can pick up.
