"""The masked-response and missing-result counterexamples must stay reproducible."""
import json
import unittest

import scope
from verify import ARCHIVE, ISSUED, balance, check_archive, controls, table, text, tsv


class BurstAndSwitch(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.runs = check_archive(ARCHIVE / "observed")

    def test_both_full_runs_fail_but_the_cut_cohorts_balance(self):
        for name, count, issues in (
            ("mysql", 150, dict(unconfirmed_creates=3, excess_target=10, invalid_audit=3)),
            ("postgres", 149, dict(unfinished=10, skipped_creates=3, missing_effect=1,
                                   missing_callback=1, rejected=1)),
        ):
            trial = self.runs[name]
            ledger = trial["reconciliation"]
            self.assertFalse(ledger["reconciled"])
            self.assertEqual({k: n for k, n in ledger["discrepancies"].items() if n}, issues)
            self.assertEqual(ledger["breakdown"]["switch"],
                             dict(targets=count, verified=count, unresolved=[], reconciled=True))
            self.assertEqual(trial["phases"]["steady"]["failure_buckets"],
                             [{"seconds": 180, "errors": {"ingest/telemetry": 1}}])
            self.assertTrue(trial["monitoring"]["no_observed_backlog"])
            self.assertGreater(trial["phases"]["burst"]["success_p99_ms"], 500)

    def test_a_candidate_is_not_a_confirmed_dispatch(self):
        data = self.runs["mysql"]["reconciliation"]["breakdown"]
        self.assertEqual(data["database_only_tasks"], [1097])
        self.assertEqual(data["database_tasks"] - data["confirmed_creates"], 1)
        rows = data["unconfirmed_creates"]
        self.assertEqual([(r["audit"], r["status"], r["possible_sql_ids_by_agents_only"]) for r in rows],
                         [(4087, 500, []), (4102, 500, []), (4103, 500, [1097])])

    def test_two_unfinished_targets_one_parent(self):
        data = self.runs["postgres"]["reconciliation"]["breakdown"]
        rows = data["unsettled_targets"]
        self.assertEqual(len(rows), 10)
        self.assertEqual({(r["key"][0], r["task_state"], r["phase"]) for r in rows},
                         {(1083, "running", "burst")})
        self.assertEqual([(r["key"], r["effects"], r["receipts"]) for r in rows
                          if r["target_state"] != "success"],
                         [([1083, 1, 90, 10805], 0, []), ([1083, 1, 355, 10806], 1, [False])])

    def test_pre_burst_gaps_and_unaccounted_requests_are_invalid(self):
        report = json.loads(text(ARCHIVE / "observed/mysql", "report.json"))
        tasks, windows = report["tasks"], report["windows"]
        created = tasks["created"]
        for rows in (created[1:], created[:-1], created[:-2] + created[-1:]):
            with self.assertRaises(ValueError):
                scope.check_dispatch(rows, tasks["run"], ISSUED, windows)

    def rebalance(self, mutate):
        folder = ARCHIVE / "observed/mysql"
        report = json.loads(text(folder, "report.json"))
        cut = json.loads(text(folder, "cut.json"))
        guard = controls(table(folder, "controls", "at_us event task attempt agent target status"), cut)
        data = dict(sql=tsv(folder, "tasks"), audits=tsv(folder, "audit"),
                    observations=tsv(folder, "effects"), inflight=tsv(folder, "inflight"),
                    held=tuple(map(int, text(folder, "held").split())),
                    resumed=int(text(folder, "resumed")), ledger=report["tasks"])
        mutate(data)
        return balance(**data, cut=cut, tests=guard, windows=report["windows"])["breakdown"]["switch"]

    def test_duplicate_effect_and_rejected_receipt_cross_the_cut(self):
        def duplicate(data):
            data["observations"].append(data["held"])

        def reject(data):
            row = next(r for r in data["ledger"]["receipts"] if r["target_id"] == data["held"][-1])
            row["accepted"] = False

        for change in (duplicate, reject):
            result = self.rebalance(change)
            self.assertFalse(result["reconciled"])
            self.assertEqual(result["unresolved"], [self.runs["mysql"]["reconciliation"]["held_key"]])

    def test_unknown_creation_must_have_an_error_audit(self):
        def change(data):
            row = next(r for r in data["audits"] if r[0] == "4087")
            row[2] = "200"
        with self.assertRaisesRegex(ValueError, "error audit"):
            self.rebalance(change)

    def test_duplicate_inflight_identity(self):
        def duplicate(data):
            data["inflight"].append(next(r for r in data["inflight"] if r[-1] == "pending"))
        with self.assertRaisesRegex(ValueError, "duplicate in-flight"):
            self.rebalance(duplicate)


if __name__ == "__main__":
    unittest.main()
