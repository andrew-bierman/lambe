---
title: Complete Lambe operator workflows
type: feat
date: 2026-12-07
---

# Complete Lambe operator workflows

## Product Contract

Operators need one view of work on their computer, guarded task actions from the TUI, and a Symphony profile that follows the pinned draft's workflow and agent contracts. Use isolated fixtures and leave the production installation and stores alone. Cross-host transport stays out of this change per the user's clarification.

| Requirement | Observable result |
| --- | --- |
| R1 | `lambe global` shows queued and active work from discoverable instances on the current computer, with source attribution. |
| R2 | Operators can move eligible tasks to a named workflow. A guarded write preserves unrelated task fields and prevents moving a claimed task. |
| R3 | Operators can explicitly confirm removal. Command adapters may advertise atomic deletion. Beads uses its guarded status update to close the task and preserve references. Its hard-delete CLI has no atomic status/assignment guard. |
| R4 | The Symphony profile renders typed issue and attempt data using strict Liquid semantics, accepts documented Codex policy values, and has fixture evidence for the applicable seams. Existing Lambe profile semantics remain compatible. |

## Planning Contract

- R1 builds on descriptor discovery and the local state API. Combine cached readiness from API descriptors with sanitized active rows from bounded, live-incarnation-checked local snapshots, including installations with the API disabled. Label readiness unavailable where it cannot be read. Preserve the JSON queue shape additively.
- R2 keeps moves within the selected instance and its configured workflows. Update routing labels in one guarded write. After the atomic claim, re-read authoritative routing before starting a workspace or harness. If a move won before the claim, release only that acquired claim and let a fresh cycle route the task. Reject a move for known pinned attempts and refuse inconsistent saved routes at dispatch. Preserve checkpoints and emit a diagnostic on mismatch.
- R3 presents Beads close and adapter deletion accurately. Offer destructive delete only after capability discovery and require typing the captured task ID to confirm against the same instance, regardless of subsequent selection. Delete must refuse external dependents. Beads close uses no force. No removal of a claimed task. Use disposable records for integration verification.
- R4 uses the spec already pinned in docs/SYMPHONY.md. Render typed metadata only in the native profile. Validate supported policy values against the Codex schema, send thread and turn sandbox fields on their respective RPCs and approval policy on both, and document defaults. Run bounded after-run hooks on cancellation if supported by the current cleanup path. Use a fixture and an explicit audit of the full core checklist. Preserve workspace ownership and credential safety. Report gaps instead of certifying unsupported behavior.

## Implementation Units

- U1 (R1). Own cmd/lambe/global.go and global tests, state API client only if needed, and the local aggregation section of docs/OPERATIONS.md. Test active work, API-disabled and stale snapshots, multiple instances, and partial failures against loopback fixtures.
- U2 (R2–R3). Own task-store mutation and command capability code, enqueue validation, the CLI action wiring, TUI actions, adapter docs, and guarded tests. Coordinate any scheduler boundary change with U3.
- U3 (R4). Own workflow rendering/settings, app-server configuration, Symphony integration evidence and docs/SYMPHONY.md. Verify first-attempt null, retry integer, nested issue metadata, strict errors, and policy wire behavior. Annotate runtime assertions still lacking evidence.
- U4 (R1–R4). Integrate the units, review authorization and races, run repository checks, and deliver the open PR with its CI outcome and residuals.

## Verification Contract

Use mise Go, fmt/lint/staticcheck/vulnerability checks and the repo's race tests. Test any Beads writes with a scratch store and the pinned bd. Keep external provider verification isolated and opt-in. No remote host, production queue or daemon is needed to prove this release.

## Definition of Done

A verified and reviewed PR covers all four implementation units. Its description names the exact Symphony coverage and any remaining checklist items, and distinguishes Beads close from hard delete.

## Deferred

Cross-host aggregation. Beads hard delete pending a guarded backend primitive. Optional Symphony worker transports and provider tools are separate from core. A real credentials integration audit is separate from the fixture evidence.
