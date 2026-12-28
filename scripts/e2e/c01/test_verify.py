import json
from pathlib import Path
import tempfile
import unittest

from curve import series
from verify import (ARCHIVE, balance, check_archive, controls, edge_status, micros, observe_client, phase,
                    table, take_over, text, tsv, verify_inputs)


class Evidence(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.root = ARCHIVE / "mysql"
        cls.report = json.loads(text(cls.root, "report.json"))
        cls.cut = json.loads(text(cls.root, "cut.json"))
        cls.events = table(cls.root, "controls", "at_us event task attempt agent target status")
        cls.guard = controls(cls.events, cls.cut)

    def audit(self, change):
        data = dict(sql=tsv(self.root, "tasks"), audits=tsv(self.root, "audit"),
                    observations=tsv(self.root, "effects"), inflight=tsv(self.root, "inflight"),
                    held=tuple(map(int, text(self.root, "held").split())),
                    resumed=int(text(self.root, "resumed")))
        change(data)
        return balance(self.report["tasks"], **data, cut=self.cut, tests=self.guard)

    def test_archived_runs_include_errors(self):
        for r in check_archive().values():
            self.assertTrue(r["reconciliation"]["reconciled"])
            self.assertEqual(r["phases"]["steady"]["failure_buckets"], [
                {"seconds": 180, "errors": {"ingest/metrics": 1}}])
            self.assertGreater(r["phases"]["burst"]["errors"], 0)
            self.assertIn("HTTP 409", r["controls"]["refused"])

    def test_edge_events_are_distinct_from_driver_errors(self):
        rows = tsv(self.root, "edge")
        windows = self.report["windows"]
        begin = micros(windows[1]["start"]) // 1000 + 1
        rows.extend([[str(begin), "r2", "upstream", "409"], ["1", "r1", "upstream", "503"]])
        result = edge_status(rows, self.cut, windows)
        self.assertEqual(result["events_by_window"]["steady"]["upstream:409"], 1)
        self.assertEqual(result["events_by_window"]["outside"]["upstream:503"], 1)
        self.assertEqual(phase(windows[1])["errors"], 1)
        rows[-1][-1] = "200"
        with self.assertRaisesRegex(ValueError, "upstream status"):
            edge_status(rows, self.cut, windows)

    def test_duplicate_effect_masks_missing(self):
        def change(rows):
            effects = rows["observations"]
            effects[8] = effects[7]
        result = self.audit(change)
        self.assertFalse(result["reconciled"])
        self.assertEqual(result["discrepancies"]["missing_effect"], 1)
        self.assertEqual(result["discrepancies"]["duplicate_effect"], 1)

    def test_wrong_target_attempt(self):
        def change(rows):
            rows["sql"][3][5] = "2"
        self.assertEqual(self.audit(change)["discrepancies"]["unfinished"], 1)

    def test_expected_failure_cannot_have_effect(self):
        def change(rows):
            rows["observations"].append([self.events[0][0], *self.events[0][2:6]])
        self.assertEqual(self.audit(change)["discrepancies"]["failed_before_effect"], 1)

    def test_no_inflight_control(self):
        with self.assertRaisesRegex(ValueError, "held effect"):
            self.audit(lambda rows: rows["inflight"].clear())

    def test_unheld_result_does_not_count(self):
        with self.assertRaisesRegex(ValueError, "held effect"):
            self.audit(lambda rows: rows.update(resumed=self.cut["start_us"] - 1))

    def test_blind_retry_accepted(self):
        events = [r[:] for r in self.events]
        next(r for r in events if r[1] == "blocked")[-1] = "HTTP 200"
        with self.assertRaisesRegex(ValueError, "control response"):
            controls(events, self.cut)

    def test_missing_audit(self):
        def change(rows):
            rows["audits"] = [row for row in rows["audits"] if row[1] != "c01-blocked"]
        with self.assertRaisesRegex(ValueError, "control audit"):
            self.audit(change)

    def test_same_token_two_holders(self):
        rows = tsv(self.root, "leases")
        r = next(x for x in rows if x[2] == "repo-scheduler" and int(x[4]) > self.cut["token"])
        r[4] = str(self.cut["token"])
        with self.assertRaisesRegex(ValueError, "reused fencing"):
            take_over(rows, self.cut)

    def test_missing_client_samples(self):
        rows = table(self.root, "availability", "start_us end_us status replica")
        with self.assertRaisesRegex(ValueError, "sampling gap"):
            observe_client(rows[:20] + rows[31:], self.cut, self.cut["start_us"]-180_000_000)

    def test_wrong_engine(self):
        with self.assertRaisesRegex(ValueError, "mixed versions"):
            verify_inputs(self.root, "postgres", self.report)

    def test_same_limits_and_driver_options_are_required(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for section, key, value in (("args", -1, "1s"), ("limits", "db", [8, "4g"])):
                manifest = json.loads(text(self.root, "inputs.json"))
                manifest[section][key] = value
                (root / "inputs.json").write_text(json.dumps(manifest))
                with self.assertRaisesRegex(ValueError, "options or resource limits"):
                    verify_inputs(root, "mysql", self.report)

    def test_baseline_cannot_be_relabelled_as_observed(self):
        with self.assertRaisesRegex(ValueError, "resource limits"):
            verify_inputs(self.root, "mysql", self.report, observed=True)

    def test_drop_error_from_time_series(self):
        window = json.loads(text(self.root, "report.json"))["windows"][1]
        for point in window["curve"]:
            point.pop("errors", None)
        with self.assertRaisesRegex(ValueError, "inconsistent request"):
            phase(window)

    def test_curve_rejects_incomplete_or_misdated_buckets(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for scenario in ("missing", "duplicate"):
                report = json.loads(text(self.root, "report.json"))
                samples = report["windows"][1]["curve"]
                if scenario == "missing":
                    samples[0]["p99_ns"].popitem()
                else:
                    samples[1]["seconds"] = samples[0]["seconds"]
                (root / "report.json").write_text(json.dumps(report))
                with self.assertRaisesRegex(ValueError, "latency data|10s series"):
                    series(root)


if __name__ == "__main__":
    unittest.main()
