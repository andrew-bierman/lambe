#!/usr/bin/env python3
"""E2E tests for adapters/br-sqlite/lambe-br-sqlite, including real br v0.7.6 interop."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ADAPTER = Path(__file__).resolve().parent / "lambe-br-sqlite"
BR_BIN = os.environ.get("BR_BIN") or shutil.which("br")


def rpc(cwd: Path, method: str, params: dict | None = None, actor: str = "lambe@test", extra_args: list[str] | None = None) -> dict:
    cmd = [str(ADAPTER), *(extra_args or [])]
    payload = json.dumps({"version": 1, "method": method, "actor": actor, "params": params or {}})
    proc = subprocess.run(cmd, cwd=cwd, input=payload, text=True, capture_output=True, check=True)
    return json.loads(proc.stdout)


class BrSqliteAdapterE2ETests(unittest.TestCase):
    def test_full_protocol_lifecycle_and_concurrency(self):
        base_tmp = os.environ.get("TMPDIR") or str(Path.home() / ".cache/lambe-vs-gc/tmp")
        Path(base_tmp).mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(dir=base_tmp, prefix="br-sqlite-e2e-") as tmp:
            repo = Path(tmp)
            caps = rpc(repo, "capabilities")["result"]
            self.assertTrue(caps["rename_task"])
            self.assertTrue(caps["move_task"])
            self.assertTrue(caps["delete_task"])
            self.assertFalse((repo / ".beads" / "beads.db").exists())

            t1 = rpc(repo, "create_task", {"title": "Task one", "labels": ["Backend"]})["result"]
            t2 = rpc(repo, "create_task", {"title": "Task two", "labels": ["frontend"]})["result"]
            self.assertEqual(t1["Labels"], ["backend"])

            ready = rpc(repo, "dispatchable", {"query": {"Statuses": ["ready"], "Labels": ["backend"]}})["result"]
            self.assertEqual([i["ID"] for i in ready], [t1["ID"]])

            # EnsureIssue idempotency + Readiness
            e1 = rpc(repo, "ensure_issue", {"key": "k-unique", "spec": {"Title": "Ensured", "Labels": ["ops"]}})["result"]
            e2 = rpc(repo, "ensure_issue", {"key": "k-unique", "spec": {"Title": "Ensured", "Labels": ["ops"]}})["result"]
            self.assertEqual(e1["ID"], e2["ID"])
            rd = rpc(repo, "readiness", {"labels": ["ops"]})["result"]
            self.assertEqual([r["ID"] for r in rd], [e1["ID"]])

            # Claim + lost_race from competing actor
            claimed = rpc(repo, "claim", {"id": t1["ID"]}, actor="lambe@host-a")["result"]
            self.assertEqual(claimed["Status"], "in_progress")
            self.assertEqual(claimed["Assignee"], "lambe@host-a")
            race = rpc(repo, "claim", {"id": t1["ID"]}, actor="lambe@host-b")
            self.assertEqual(race["error"]["code"], "lost_race")

            # Heartbeat ownership
            self.assertEqual(rpc(repo, "heartbeat", {"id": t1["ID"]}, actor="lambe@host-a")["result"], {})
            self.assertEqual(rpc(repo, "heartbeat", {"id": t1["ID"]}, actor="lambe@host-b")["error"]["code"], "not_owner")

            # Attempts & metadata
            rpc(repo, "put_attempt", {"attempt": {"SessionID": "s1", "Number": 1, "PGID": 4242, "ProcessIdentity": "pid:4242"}})
            self.assertEqual(len(rpc(repo, "attempts", {"session_id": "s1"})["result"]), 1)
            self.assertEqual(len(rpc(repo, "list_attempts")["result"]), 1)
            rpc(repo, "put_metadata", {"id": t1["ID"], "key": "k1", "value": "v1"})
            self.assertEqual(rpc(repo, "get_metadata", {"id": t1["ID"], "key": "k1"})["result"], "v1")

            # Enqueue receipt idempotency + move/rename/delete on open t2
            rpc(repo, "add_workflow_label", {"id": t2["ID"], "label": "lane:a", "receipt": "rcpt-1"})
            self.assertTrue(rpc(repo, "has_enqueue_receipt", {"id": t2["ID"], "receipt": "rcpt-1"})["result"])
            rpc(repo, "rename_task", {"id": t2["ID"], "title": "Task two renamed", "if_status": "open", "if_assignee": ""})
            rpc(repo, "move_task", {"id": t2["ID"], "label": "lane:b", "remove_labels": ["lane:a"], "if_status": "open", "if_assignee": ""})
            t2_now = rpc(repo, "dispatchable", {"query": {"IDs": [t2["ID"]]}})["result"][0]
            self.assertEqual(t2_now["Title"], "Task two renamed")
            self.assertEqual(sorted(t2_now["Labels"]), ["frontend", "lane:b"])

            # CAS close mismatch -> lost_race, matching actor -> closed
            bad_close = rpc(repo, "close", {"id": t1["ID"], "if_assignee": "lambe@host-b", "reason": "nope"})
            self.assertEqual(bad_close["error"]["code"], "lost_race")
            rpc(repo, "close", {"id": t1["ID"], "if_assignee": "lambe@host-a", "reason": "done"})
            self.assertEqual(rpc(repo, "issue_status", {"id": t1["ID"]})["result"], "closed")

            # Events journal monotonic
            ev = rpc(repo, "events", {"since": 0})["result"]
            self.assertGreaterEqual(len(ev), 4)
            self.assertTrue(all(ev[i]["Seq"] < ev[i + 1]["Seq"] for i in range(len(ev) - 1)))

            # Delete & tombstone & defer/wake & release/reclaim & needs_human
            rpc(repo, "delete_task", {"id": t2["ID"], "if_status": "open", "if_assignee": ""})
            self.assertEqual(rpc(repo, "issue_status", {"id": t2["ID"]})["result"], "")

            rpc(repo, "defer", {"id": e1["ID"], "until": "2020-01-01T00:00:00Z", "reason": "past-wake"})
            woken = rpc(repo, "dispatchable", {"query": {"Statuses": ["ready"], "Labels": ["ops"]}})["result"]
            self.assertEqual([i["ID"] for i in woken], [e1["ID"]])

            rpc(repo, "claim", {"id": e1["ID"]}, actor="lambe@host-a")
            rpc(repo, "release", {"id": e1["ID"]}, actor="lambe@host-a")
            self.assertEqual(rpc(repo, "issue_status", {"id": e1["ID"]})["result"], "open")

            rpc(repo, "claim", {"id": e1["ID"]}, actor="lambe@host-a")
            rpc(repo, "reclaim", {"older_than_ms": 0, "ids": [e1["ID"]]})
            self.assertEqual(rpc(repo, "issue_status", {"id": e1["ID"]})["result"], "open")

            rpc(repo, "needs_human", {"id": e1["ID"], "reason": "gate red", "last_gate_output": "FAIL"})
            self.assertEqual(rpc(repo, "issue_status", {"id": e1["ID"]})["result"], "needs-human")
            self.assertEqual(rpc(repo, "get_metadata", {"id": e1["ID"], "key": "lambe_needs_human_reason"})["result"], "gate red")

            rpc(repo, "tombstone", {"id": e1["ID"]})
            self.assertTrue(rpc(repo, "is_tombstoned", {"id": e1["ID"]})["result"])

    @unittest.skipUnless(BR_BIN and Path(BR_BIN).exists(), "requires br binary")
    def test_real_br_cli_interoperability(self):
        base_tmp = os.environ.get("TMPDIR") or str(Path.home() / ".cache/lambe-vs-gc/tmp")
        Path(base_tmp).mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(dir=base_tmp, prefix="br-cli-interop-") as tmp:
            repo = Path(tmp)
            subprocess.run(["git", "init", "-q", "-b", "main"], cwd=repo, check=True)
            subprocess.run([BR_BIN, "init"], cwd=repo, check=True, capture_output=True)
            created = subprocess.run(
                [BR_BIN, "create", "Real br issue", "--type", "task", "--json"],
                cwd=repo, check=True, capture_output=True, text=True,
            )
            iid = json.loads(created.stdout)["id"]

            ready = rpc(repo, "dispatchable", {"query": {"Statuses": ["open"]}})["result"]
            self.assertEqual([i["ID"] for i in ready], [iid])

            rpc(repo, "claim", {"id": iid}, actor="lambe@pilot")
            rpc(repo, "close", {"id": iid, "if_assignee": "lambe@pilot", "reason": "verified"}, extra_args=["--sync-jsonl", "--br-bin", BR_BIN])

            br_closed = subprocess.run([BR_BIN, "list", "--status", "closed", "--json"], cwd=repo, check=True, capture_output=True, text=True)
            closed_data = json.loads(br_closed.stdout)
            closed_issues = closed_data if isinstance(closed_data, list) else closed_data.get("issues", [])
            self.assertTrue(any(i["id"] == iid for i in closed_issues))
            self.assertTrue((repo / ".beads" / "issues.jsonl").is_file())
            self.assertIn(iid, (repo / ".beads" / "issues.jsonl").read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
