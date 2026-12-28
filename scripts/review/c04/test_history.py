import json
import unittest
from dataclasses import replace

from history import PRIVATE, Rights, decide
from replay import HERE, KU, challenges, pinned, run


class HistoricalEvidence(unittest.TestCase):
    def setUp(self):
        self.ku = pinned(HERE / "handoffs.json", KU)
        self.q = {row["case"]: row["selector"] for row in self.ku["positive"]}
        self.inv = json.loads((HERE / "inventory.json").read_bytes())
        self.auth = Rights(hosts=frozenset(self.inv["current_projects"]))

    def check(self, q, **kwargs):
        return decide(q, self.inv, self.auth, self.auth, **kwargs)[0]

    def test_two_identical_names_and_node_migration(self):
        out = {k: self.check(q) for k, q in self.q.items()}
        self.assertEqual({k: v["delta_throttled"] for k, v in out.items() if v["delta_throttled"]},
                         {"pulse": 41})
        self.assertNotEqual(out["control"]["host"], out["pulse"]["host"])
        self.assertEqual(out["rebuilt"]["host"], out["pulse"]["host"])
        self.assertNotEqual(out["rebuilt"]["container_id"], out["pulse"]["container_id"])
        self.assertNotEqual(out["rebuilt"]["host"], out["rescheduled"]["host"])
        # Output must not depend on row order or the case name.
        for key in ("bindings", "placements", "samples"):
            self.inv[key].reverse()
        self.assertEqual(out, {k: self.check(q) for k, q in self.q.items()})

    def test_late_sample_keeps_its_original_owner(self):
        old, new = self.q["short"], self.q["new-root"]
        arrival = self.inv["late"]["received_ns"]
        self.assertLess(old["until_ns"], new["from_ns"])
        self.assertGreater(arrival, new["at_ns"])
        self.assertEqual(old["at_ns"], self.inv["late"]["at_ns"])
        self.assertNotEqual(old["root_uid"], new["root_uid"])
        self.assertNotEqual(self.check(old)["container_id"], self.check(new)["container_id"])
        self.assertEqual(self.check(dict(old, at_ns=arrival)), PRIVATE)
        self.assertEqual(self.check(dict(new, root_uid=old["root_uid"])), PRIVATE)

    def test_no_selector_or_controller_chain_fallback(self):
        q = self.q["pulse"]
        self.assertEqual(self.check(None), PRIVATE)
        self.assertEqual(self.check(dict(q, project="project-a")), PRIVATE)
        for key in q:
            self.assertEqual(self.check({k: v for k, v in q.items() if k != key}), PRIVATE)
            self.assertEqual(self.check(dict(q, **{key: None})), PRIVATE)

    def test_half_open_and_crossing_revision(self):
        q = self.q["pulse"]
        at = q["at_ns"]
        binding = next(b for b in self.inv["bindings"] if b["anchor"] == q["anchor"])
        binding["from_ns"] = at
        self.assertEqual(self.check(q), PRIVATE)
        narrow = dict(q, from_ns=at, until_ns=at+1)
        self.assertEqual(self.check(narrow)["display"], "matched")
        self.assertEqual(self.check(narrow, uncertainty_ns=1), PRIVATE)
        self.inv["bindings"].append(dict(binding, revision="old", from_ns=at-1, until_ns=at))
        self.assertEqual(self.check(narrow)["display"], "matched")
        self.inv["bindings"][-1]["until_ns"] += 1
        self.assertEqual(self.check(narrow), PRIVATE)

    def test_revoke_after_prepare(self):
        q = self.q["pulse"]
        self.assertEqual(self.check(q)["display"], "matched")
        for key, (view, reason) in challenges(q, self.inv, self.auth):
            with self.subTest(reason=key):
                self.assertEqual(view, {"display": "unavailable"})
                self.assertNotEqual(reason, "matched")

    def test_wrong_container_even_on_authorized_host(self):
        q = self.q["pulse"]
        sample = next(s for s in self.inv["samples"] if s["at_ns"] == q["at_ns"])
        for key in ("container_id", "host", "node_uid", "pod_uid", "runtime"):
            original = sample[key]
            sample[key] = "0"*64
            self.assertEqual(self.check(q), PRIVATE)
            sample[key] = original

    def test_no_gain_from_new_permissions(self):
        q = self.q["pulse"]
        b_only = replace(self.auth, projects=frozenset(["project-b"]))
        self.assertEqual(decide(q, self.inv, b_only, self.auth)[0], PRIVATE)
        self.assertEqual(decide(q, self.inv, self.auth, b_only)[0], PRIVATE)
        self.inv["current_projects"][self.check(q)["host"]] = "project-b"
        self.assertEqual(self.check(q), PRIVATE)

    def test_source_rejections_never_need_inventory(self):
        report = run(self.ku, self.inv)
        self.assertEqual(len(report["denied"]), 60)
        for row in self.ku["denied"]:
            self.assertEqual(decide(row.get("selector"), None, None, None), (PRIVATE, "no-selection"))
        self.assertEqual([r["trace"] for r in report["positive"]],
                         [r["audit"][-1]["trace"] for r in self.ku["positive"]])


if __name__ == "__main__":
    unittest.main()
