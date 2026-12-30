import json
import unittest
from concurrent.futures import ThreadPoolExecutor
from dataclasses import replace

from review import Access, INDEX, Trial, fixture, retest, usable
from replay import simulate, stale_check


class CaseStudy(unittest.TestCase):
    def setUp(self):
        self.t, self.a = Trial(), Access()
        self.preview = self.t.show(self.a, list(INDEX))

    def submit(self):
        return self.t.confirm(self.a, "K1", self.preview, consent=True)

    def start(self):
        self.submit()
        self.t.send(self.a, "K1")
        return self.t.read(self.a, "K1")["digest"]

    def complete(self):
        stamp = self.start()
        self.t.finish(self.a, "K1", "Q1", "L1", stamp, fixture("advice"))

    def test_no_context_leak_or_unconfirmed_request(self):
        self.t.source["private_context"] = "not-for-review"
        self.t.source["records"][0]["raw"] = "not-for-review"
        trimmed = self.t.show(self.a, ["ev_001"])
        self.assertEqual(len(trimmed["records"]), 1)
        self.assertNotIn("not-for-review", json.dumps(trimmed))
        self.assertNotIn("host-A", json.dumps(trimmed))
        with self.assertRaises(ValueError):
            self.t.confirm(self.a, "K1", trimmed)
        with self.assertRaises(ValueError):
            self.t.confirm(self.a, "K1", dict(trimmed, project="other"), consent=True)
        for refs in ([], ["ev_004"], ["ev_001", "ev_001"]):
            with self.assertRaises(ValueError):
                self.t.show(self.a, refs)
        self.assertFalse(self.t.jobs)

    def test_parallel_clicks_conflicts_and_unknown(self):
        def click(_):
            q = self.submit()
            return q, self.t.send(self.a, "K1")

        with ThreadPoolExecutor(8) as pool:
            self.assertEqual(list(pool.map(click, range(40))), [("Q1", "pending")] * 40)
        for changes in ({"config": "new"}, {"shown": self.t.show(self.a, ["ev_001"])}):
            with self.assertRaisesRegex(ValueError, "conflict"):
                self.t.confirm(self.a, "K1", consent=True, **{"shown": self.preview, **changes})
        stamp = self.t.read(self.a, "K1")["digest"]
        self.t.finish(self.a, "K1", "Q1", "L1", stamp, None)
        self.assertEqual(click(0), ("Q1", "unknown"))
        with self.assertRaises(ValueError):
            self.t.finish(self.a, "K1", "Q1", "L1", stamp, fixture("advice"))
        self.assertEqual(self.t.sends, 1)
        self.assertNotIn("original", self.t.read(self.a, "K1"))

    def test_citation_scope_and_semantic_counterexamples(self):
        stamp = self.start()
        for req, session, d in (("Q2", "L1", stamp), ("Q1", "L2", stamp), ("Q1", "L1", "x")):
            with self.assertRaises(ValueError):
                self.t.finish(self.a, "K1", req, session, d, fixture("advice"))
        for field in ("opposing_ids", "status", "execution", "root_cause"):
            wrong = fixture("advice")
            if field == "opposing_ids":
                wrong["claims"][0][field] = ["ev_001"]
            else:
                wrong["conclusion"][field] = "verified"
            with self.assertRaises(ValueError):
                self.t.finish(self.a, "K1", "Q1", "L1", stamp, wrong)
        self.assertNotIn("original", self.t.read(self.a, "K1"))

    def test_redacted_snapshot_cannot_borrow_a_reference(self):
        auth = replace(self.a, host_read=False)
        shown = self.t.show(auth, ["ev_001", "ev_002"])
        q = self.t.confirm(auth, "K1", shown, consent=True)
        self.t.send(auth, "K1")
        with self.assertRaisesRegex(ValueError, "outside"):
            self.t.finish(auth, "K1", q, "L1", self.t.read(auth, "K1")["digest"], fixture("advice"))

    def test_runtime_checks_at_every_boundary(self):
        stamp = self.start()
        for k, v in (("subject", "u2"), ("session", "sync"), ("organization", "org2"),
                     ("department", "new"), ("project", "B"), ("generation", "A2"),
                     ("member", False), ("historical_read", False), ("host_read", False),
                     ("mapped", False), ("ai", False)):
            a = replace(self.a, **{k: v})
            for path in (
                lambda: self.t.show(a, list(INDEX)),
                lambda: self.t.confirm(a, "K1", self.preview, consent=True),
                lambda: self.t.send(a, "K1"),
                lambda: self.t.finish(a, "K1", "Q1", "L1", stamp, fixture("advice")),
                lambda: self.t.read(a, "K1"),
                lambda: self.t.record(a, "K1", "V1", "F1", "accept"),
            ):
                with self.subTest(k=k), self.assertRaises(PermissionError):
                    path()

    def test_authorization_loss_before_send_and_before_read(self):
        self.submit()
        self.t.revoke()
        with self.assertRaises(PermissionError):
            self.t.send(self.a, "K1")
        self.assertEqual(self.t.sends, 0)
        self.t.confirm(self.a, "K2", self.preview, consent=True)
        self.t.send(self.a, "K2")
        job = self.t.read(self.a, "K2")
        self.t.stop()
        with self.assertRaises(PermissionError):
            self.t.finish(self.a, "K2", "Q2", "L2", job["digest"], fixture("advice"))
        self.t.enabled = True
        with self.assertRaises(PermissionError):
            self.t.read(self.a, "K2")

    def test_stale_conflicting_or_replaced_records(self):
        self.complete()
        for k, v in (("quality", "stale"), ("observed_at", "2026-12-20T10:00:00Z"),
                     ("resource_id", "A2"), ("unit", "seconds"), ("value", 0)):
            self.t.source = fixture("input")
            self.t.source["records"][0][k] = v
            with self.assertRaises(ValueError):
                self.t.read(self.a, "K1")
        self.t.source = fixture("input")
        self.t.source["records"].append(self.t.source["records"][0])
        with self.assertRaises(ValueError):
            self.t.show(self.a, list(INDEX))
        self.assertEqual(stale_check(fixture("stale"))["blocked_citations"], 15)
        item = self.preview["records"][0]
        self.assertFalse(usable(dict(item, quality="stale"), self.preview["observed_window"]))
        self.assertFalse(usable(dict(item, observed_at="2026-12-20T10:00:00Z"), self.preview["observed_window"]))

    def test_independent_versions_and_no_ai_fallback(self):
        self.complete()
        for i, decision in enumerate(("accept", "reject", "supplement"), 1):
            for _ in range(2):
                self.t.record(self.a, "K1", "V1", f"F{i}", decision)
        with self.assertRaises(ValueError):
            self.t.record(self.a, "K1", "V1", "F1", "pending")
        with self.assertRaises(ValueError):
            self.t.record(self.a, "K1", "V2", "F4", "reject")
        read = self.t.read(self.a, "K1")
        read["original"].clear()
        self.assertEqual(self.t.read(self.a, "K1")["original"], fixture("advice"))
        self.assertEqual(read["status"], "unverified")
        self.t.stop()
        off = replace(self.a, ai=False)
        self.assertEqual([r["previous"] for r in self.t.manual(off, "K1")["feedback"]], [None, "F1", "F2"])
        with self.assertRaises(PermissionError):
            self.t.manual(replace(off, member=False), "K1")
        with self.assertRaises(PermissionError):
            self.t.read(off, "K1")
        self.assertEqual(retest(off, value=40)["verdict"], "not-improved")

    def test_window_generation_and_threshold(self):
        good = retest(self.a, completed="10:05")
        self.assertTrue(good["over_limit"])
        self.assertEqual(good["change_percent"], 60)
        for invalid in ({"completed": "10:06"}, {"completed": ""}, {"samples": 0},
                        {"quality": "stale"}, {"observed": "10:15"}, {"generation": "A2"}):
            outcome = retest(self.a, **invalid)
            self.assertEqual(outcome["verdict"], "inconclusive")
            self.assertNotIn("change_percent", outcome)
        with self.assertRaises(PermissionError):
            retest(replace(self.a, project="X"))

    def test_snapshot_and_retest_share_only_original_case(self):
        report = simulate()
        job = report["example"]
        self.assertEqual(job["references"], INDEX)
        self.assertEqual(job["binding"]["attempt"], 2)
        self.assertEqual(report["comparisons"][0]["attempt"], 1)
        self.assertEqual(job["binding"]["case_ref"], report["comparisons"][0]["case_ref"])
        self.assertEqual(job["snapshot"], fixture("input"))
        self.assertEqual(job["original"], fixture("advice"))


if __name__ == "__main__":
    unittest.main()
