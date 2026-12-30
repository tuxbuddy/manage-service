import copy
import json
from pathlib import Path
import unittest

from capacity_report import phase, read, reconcile, summary

ROOT = Path(__file__).resolve().parents[2] / "docs/reports/b01"


class LedgerTest(unittest.TestCase):
    def setUp(self):
        self.ledger = {"run": "trial", "created": [
            {"request_id": "trial-1", "task_id": 7, "attempt_id": 1, "agents": [10, 11]}],
            "receipts": [{"task_id": 7, "attempt_id": 1, "agent_id": i, "target_id": 100 + i, "accepted": True}
                         for i in (10, 11)]}
        self.db = [["7", "1", "success", str(100+i), str(i), "1", "success", "1", "1"] for i in (10, 11)]
        self.audit = [["1", "trial-1", "200", "ops.create", "user"]]

    def check(self):
        return reconcile(self.ledger, self.db, self.audit, 2)

    def test_exact(self):
        self.assertTrue(self.check()["ok"])

    def test_duplicate_hiding_loss(self):
        r = self.ledger["receipts"]
        r[0] = r[1]
        result = self.check()
        self.assertFalse(result["ok"])
        self.assertEqual(result["errors"]["missing_receipt"], 1)
        self.assertEqual(result["errors"]["duplicate_receipt"], 1)

    def test_stale_attempt_or_agent_swap(self):
        for key in ("task_id", "attempt_id", "agent_id", "target_id", "accepted"):
            with self.subTest(key=key):
                row = self.ledger["receipts"][0]
                original = row[key]
                row[key] = 0
                self.assertFalse(self.check()["ok"])
                row[key] = original

    def test_sql_or_audit_not_equivalent(self):
        for column in range(9):
            with self.subTest(column=column):
                old = self.db[0][column]
                self.db[0][column] = "0"
                self.assertFalse(self.check()["ok"])
                self.db[0][column] = old
        for col in range(5):
            old = self.audit[0][col]
            self.audit[0][col] = "0"
            self.assertFalse(self.check()["ok"])
            self.audit[0][col] = old
        self.audit.append(self.audit[0])
        self.assertFalse(self.check()["ok"])
        self.audit.clear()
        self.assertFalse(self.check()["ok"])

    def test_archived_results(self):
        for db in ("mysql", "postgres"):
            d = ROOT / db
            self.assertEqual(summary(d), json.loads((d / "summary.json").read_text()))
            s = summary(d)
            self.assertTrue(s["measured_steady_ok"])
            self.assertFalse(s["phases"]["burst"]["checks"]["success_latency"])
            self.assertEqual(s["phases"]["burst"]["checks"]["coverage"], db == "mysql")

    def test_failures_limits_missing_samples_and_threshold(self):
        saved = json.loads(read(ROOT / "mysql", "report.json"))["windows"][1]
        for key, value in (("errors", 1), ("timeouts", 1), ("http_429", 1), ("p99_ns", 500000000)):
            row = copy.deepcopy(saved)
            row["classes"][0][key] = value
            self.assertFalse(all(phase(row, 1000)["checks"].values()), key)
        for key in ("audit_dropped_total", "bpf_duplicate", "bpf_stale"):
            row = copy.deepcopy(saved)
            row["samples"][-1][key] += 1
            self.assertFalse(all(phase(row, 1000)["checks"].values()), key)
        saved["samples"].pop(1)
        self.assertFalse(phase(saved, 1000)["checks"]["sampled"])


if __name__ == "__main__":
    unittest.main()
