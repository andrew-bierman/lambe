#!/usr/bin/env python3
"""E2E tests for adapters/br-sqlite/lambe-br-sqlite, including real br v0.7.6 interop."""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor, wait
from contextlib import closing
from datetime import datetime, timedelta, timezone
import importlib.machinery
import importlib.util
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest

ADAPTER = Path(__file__).resolve().parent / "lambe-br-sqlite"
BR_BIN = os.environ.get("BR_BIN") or shutil.which("br")


def rpc(cwd: Path, method: str, params: dict | None = None, actor: str = "lambe@test", extra_args: list[str] | None = None) -> dict:
    cmd = [str(ADAPTER), *(extra_args or [])]
    payload = json.dumps({"version": 1, "method": method, "actor": actor, "params": params or {}})
    proc = subprocess.run(cmd, cwd=cwd, input=payload, text=True, capture_output=True, check=True)
    return json.loads(proc.stdout)


def ids_of(cwd: Path, query: dict) -> list[str]:
    return sorted(i["ID"] for i in rpc(cwd, "dispatchable", {"query": query})["result"])


READY = {"Statuses": ["ready"], "Unlimited": True}


class BrSqliteAdapterE2ETests(unittest.TestCase):
    def workspace(self) -> Path:
        base_tmp = os.environ.get("TMPDIR") or str(Path.home() / ".cache/lambe-vs-gc/tmp")
        Path(base_tmp).mkdir(parents=True, exist_ok=True)
        tmp = tempfile.TemporaryDirectory(dir=base_tmp, prefix="br-sqlite-e2e-")
        self.addCleanup(tmp.cleanup)
        return Path(tmp.name)

    def create(self, repo: Path, title: str) -> str:
        return rpc(repo, "create_task", {"title": title})["result"]["ID"]

    def sql(self, repo: Path, statement: str, *args) -> list[tuple]:
        with closing(sqlite3.connect(repo / ".beads" / "beads.db", timeout=30)) as conn, conn:
            return conn.execute(statement, args).fetchall()

    def status(self, repo: Path, iid: str) -> str:
        return rpc(repo, "issue_status", {"id": iid})["result"]

    def test_ready_front_excludes_what_br_never_offers(self):
        repo = self.workspace()
        ids = {name: self.create(repo, name) for name in (
            "blocker", "epic", "kid", "blocked_parent", "blocked_kid", "blocked_grandkid",
            "pinned", "template", "later")}
        self.sql(repo, "UPDATE issues SET issue_type='epic' WHERE id=?", ids["epic"])
        self.sql(repo, "UPDATE issues SET pinned=1 WHERE id=?", ids["pinned"])
        self.sql(repo, "UPDATE issues SET is_template=1 WHERE id=?", ids["template"])
        self.sql(repo, "UPDATE issues SET defer_until='2999-01-01T00:00:00Z' WHERE id=?", ids["later"])
        for issue, target, kind in (
            ("kid", "epic", "parent-child"),
            ("blocked_parent", "blocker", "blocks"),
            ("blocked_kid", "blocked_parent", "parent-child"),
            ("blocked_grandkid", "blocked_kid", "parent-child"),
        ):
            self.sql(repo, "INSERT INTO dependencies(issue_id, depends_on_id, type) VALUES (?, ?, ?)", ids[issue], ids[target], kind)

        self.assertEqual(ids_of(repo, READY), sorted([ids["blocker"], ids["kid"]]))
        rows = {r["ID"]: r for r in rpc(repo, "readiness")["result"]}
        self.assertEqual(sorted(i for i, r in rows.items() if not r["blocked"]), sorted([ids["blocker"], ids["kid"]]))
        self.assertEqual([b["ID"] for b in rows[ids["blocked_grandkid"]]["blocked_by"]], [ids["blocked_parent"]])

        for done in ("blocker", "kid"):
            rpc(repo, "close", {"id": ids[done], "reason": "done"})
        self.assertEqual(ids_of(repo, READY), sorted(ids[n] for n in ("epic", "blocked_parent", "blocked_kid", "blocked_grandkid")))

    def test_id_refresh_reports_completed_and_unfamiliar_statuses(self):
        # Lambe rejects a whole ID refresh when one row lacks a known status,
        # so a single odd issue would stall every running session.
        repo = self.workspace()
        done, draft, gone = (self.create(repo, t) for t in ("done", "draft", "gone"))
        rpc(repo, "close", {"id": done, "reason": "green"})
        rpc(repo, "tombstone", {"id": done})
        self.sql(repo, "UPDATE issues SET status='draft' WHERE id=?", draft)
        rpc(repo, "delete_task", {"id": gone, "if_status": "open", "if_assignee": ""})
        rows = rpc(repo, "dispatchable", {"query": {"IDs": [done, draft, gone], "IncludeClosed": True}})["result"]
        self.assertEqual({r["ID"]: (r["Status"], r["State"]) for r in rows},
                         {done: ("closed", "closed"), draft: ("blocked", "draft")})
        self.assertTrue(rpc(repo, "is_tombstoned", {"id": done})["result"])
        self.assertEqual([self.status(repo, i) for i in (done, draft, gone)], ["closed", "blocked", ""])

    def test_defer_cannot_take_a_peers_claim_or_reopen_closed_work(self):
        repo = self.workspace()
        iid = self.create(repo, "contested")
        past = {"id": iid, "until": "2020-01-01T00:00:00Z", "reason": "limit"}
        rpc(repo, "claim", {"id": iid}, actor="peer")
        self.assertEqual(rpc(repo, "defer", past, actor="stale").get("error", {}).get("code"), "not_owner")
        self.assertEqual(rpc(repo, "heartbeat", {"id": iid}, actor="peer").get("result"), {})
        rpc(repo, "close", {"id": iid, "if_assignee": "peer"}, actor="peer")
        self.assertEqual(rpc(repo, "defer", past, actor="peer").get("error", {}).get("code"), "not_owner")
        self.assertEqual(self.status(repo, iid), "closed")

    def test_defer_honors_offsets_and_nanoseconds(self):
        # Go sends local offsets and up to nine fractional digits.
        repo = self.workspace()
        for offset in (-5, 9):
            zone = timezone(timedelta(hours=offset))
            for delta, want in ((timedelta(hours=1), "deferred"), (timedelta(minutes=-1), "open")):
                iid = self.create(repo, f"defer {offset} {want}")
                local = (datetime.now(timezone.utc) + delta).astimezone(zone)
                until = local.strftime("%Y-%m-%dT%H:%M:%S.123456789") + f"{offset:+03d}:00"
                self.assertEqual(rpc(repo, "defer", {"id": iid, "until": until})["result"], {})
                ids_of(repo, READY)
                self.assertEqual(self.status(repo, iid), want, until)
        self.assertIn("error", rpc(repo, "defer", {"id": self.create(repo, "bad"), "until": "soon"}))

    def test_wake_keeps_a_concurrent_new_defer(self):
        repo = self.workspace()
        iid = self.create(repo, "snoozed again")
        rpc(repo, "defer", {"id": iid, "until": "2020-01-01T00:00:00Z"})
        loader = importlib.machinery.SourceFileLoader("lambe_br_sqlite", str(ADAPTER))
        spec = importlib.util.spec_from_loader(loader.name, loader)
        adapter = importlib.util.module_from_spec(spec)
        cached, sys.dont_write_bytecode = sys.dont_write_bytecode, True
        try:
            loader.exec_module(adapter)
        finally:
            sys.dont_write_bytecode = cached

        class Interleaved(sqlite3.Connection):
            def execute(conn, statement, *args):
                if statement == "BEGIN IMMEDIATE":
                    rpc(repo, "defer", {"id": iid, "until": "2999-01-01T00:00:00Z"})
                return super().execute(statement, *args)

        with closing(sqlite3.connect(repo / ".beads" / "beads.db", isolation_level=None, factory=Interleaved)) as conn:
            conn.row_factory = sqlite3.Row
            adapter.wake_deferred_issues(conn)
        self.assertEqual(self.status(repo, iid), "deferred")

    def test_reclaim_leaves_work_without_a_lambe_lease(self):
        repo = self.workspace()
        human, taken_over, expired = (self.create(repo, t) for t in ("human", "taken over", "expired"))
        self.sql(repo, "UPDATE issues SET status='in_progress', assignee='bob' WHERE id=?", human)
        for iid in (taken_over, expired):
            rpc(repo, "claim", {"id": iid}, actor="lambe@dead")
        self.sql(repo, "UPDATE issues SET assignee='bob' WHERE id=?", taken_over)
        rpc(repo, "reclaim", {"older_than_ms": 0, "ids": None})
        self.assertEqual([self.status(repo, i) for i in (human, taken_over, expired)], ["in_progress", "in_progress", "open"])

    def test_failed_export_does_not_fail_a_committed_write(self):
        repo = self.workspace()
        broken = repo / "br"
        broken.write_text("#!/bin/sh\nexit 7\n")
        broken.chmod(0o755)
        for br in (repo / "missing-br", broken):
            iid = self.create(repo, "exported")
            got = rpc(repo, "claim", {"id": iid}, extra_args=["--sync-jsonl", "--br-bin", str(br)])
            self.assertEqual(got.get("result", {}).get("Assignee"), "lambe@test", got)

    def test_first_use_waits_for_another_opener(self):
        # Two first calls race to switch the new database to WAL, and SQLite
        # refuses the loser at once instead of honoring its busy timeout.
        repo = self.workspace()
        (repo / ".beads").mkdir()
        with closing(sqlite3.connect(repo / ".beads" / "beads.db", isolation_level=None)) as other, ThreadPoolExecutor(1) as pool:
            other.execute("BEGIN IMMEDIATE")
            call = pool.submit(rpc, repo, "create_task", {"title": "first"})
            wait([call], timeout=1)
            other.execute("ROLLBACK")
            self.assertIn("result", call.result())

    def test_concurrent_claims_have_one_winner(self):
        repo = self.workspace()
        target = self.create(repo, "contested")
        with ThreadPoolExecutor(12) as pool:
            replies = list(pool.map(lambda i: rpc(repo, "claim", {"id": target}, actor=f"host-{i}"), range(12)))
        winners = [r["result"]["Assignee"] for r in replies if "result" in r]
        self.assertEqual(len(winners), 1, replies)
        self.assertEqual({r["error"]["code"] for r in replies if "error" in r}, {"lost_race"})
        self.assertEqual(self.sql(repo, "SELECT assignee FROM issues WHERE id=?", target), [(winners[0],)])

    def br(self, repo: Path, *args: str) -> str:
        return subprocess.run([BR_BIN, *args], cwd=repo, check=True, capture_output=True, text=True).stdout

    @unittest.skipUnless(BR_BIN and Path(BR_BIN).exists(), "requires br binary")
    def test_real_br_agrees_after_adapter_writes(self):
        repo = self.workspace()
        subprocess.run(["git", "init", "-q", "-b", "main"], cwd=repo, check=True)
        self.br(repo, "init")

        def create(title: str, *args: str) -> str:
            return json.loads(self.br(repo, "create", title, "--json", *args))["id"]

        def br_ready() -> list[str]:
            return sorted(i["id"] for i in json.loads(self.br(repo, "ready", "--json")))

        epic = create("epic", "--type", "epic")
        kid = create("kid", "--parent", epic)
        blocker, dependent, junk = create("blocker"), create("dependent"), create("junk")
        create("grandkid", "--parent", dependent)
        self.br(repo, "dep", "add", dependent, blocker)
        self.assertEqual(ids_of(repo, READY), br_ready())

        sync = ["--sync-jsonl", "--br-bin", BR_BIN]
        rpc(repo, "delete_task", {"id": junk, "if_status": "open", "if_assignee": ""}, extra_args=sync)
        for iid in (blocker, kid):
            rpc(repo, "claim", {"id": iid}, extra_args=sync)
            rpc(repo, "close", {"id": iid, "if_assignee": "lambe@test", "reason": "green"}, extra_args=sync)
            rpc(repo, "tombstone", {"id": iid}, extra_args=sync)
        self.assertIn(dependent, br_ready())
        self.assertEqual(ids_of(repo, READY), br_ready())

        records = [json.loads(line) for line in (repo / ".beads" / "issues.jsonl").read_text(encoding="utf-8").splitlines()]
        exported = {r["id"]: r["status"] for r in records}
        self.assertEqual([exported[i] for i in (blocker, kid, junk)], ["closed", "closed", "tombstone"])
        doctor = subprocess.run([BR_BIN, "doctor"], cwd=repo, capture_output=True, text=True).stdout
        self.assertNotIn("ERROR", doctor)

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
