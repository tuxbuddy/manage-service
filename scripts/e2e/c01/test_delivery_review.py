import json
import unittest

from delivery_review import ROOT, audit, check_archive, identities, trace
from verify import table, text, tsv


class DeliveryEvidence(unittest.TestCase):
    def setUp(self):
        root = ROOT / "mysql"
        self.inputs = [tsv(root, name) for name in ("requests", "tasks", "inflight")]
        self.keys, _ = identities(*self.inputs)
        self.controls = table(root, "controls", "at_us event task attempt agent target status")
        self.effects = tsv(root, "effects")
        self.cut = json.loads(text(root, "cut.json"))

    def replay(self):
        return trace(self.controls, self.keys, self.effects, self.cut)

    def test_unconfirmed_delivery_is_preserved(self):
        for data in check_archive().values():
            self.assertFalse(data["reconciled"])
            self.assertEqual(data["blocked_retries"], 2)
            self.assertEqual({name: (case["final"], case["effects"]) for name, case in data["cases"].items()},
                             {"lost-create": ("success", 1), "lost-pull": ("unknown", 0),
                              "lost-result": ("success", 1)})

    def test_wrong_payload_even_if_same_counts(self):
        rows = self.inputs[0]
        rows[0][-1], rows[1][-1] = rows[1][-1], rows[0][-1]
        with self.assertRaisesRegex(ValueError, "SQL"):
            identities(*self.inputs)

    def test_control_missing_at_stop(self):
        self.inputs[-1].pop()
        with self.assertRaisesRegex(ValueError, "pre-stop"):
            identities(*self.inputs)

    def test_duplicate_or_phantom_execution(self):
        self.effects.append(self.effects[1])
        with self.assertRaisesRegex(ValueError, "simulated effect"):
            self.replay()
        self.effects[-1] = [self.effects[1][0], *self.keys["lost-pull"]]
        with self.assertRaisesRegex(ValueError, "simulated effect"):
            self.replay()

    def test_execute_only_after_timeout(self):
        self.effects[-1][0] = self.controls[-4][0]
        with self.assertRaisesRegex(ValueError, "delivery interval"):
            self.replay()

    def test_no_early_unknown(self):
        for row in self.controls:
            if row[1] == "pull-wait":
                row[-1] = "unknown/unknown"
        with self.assertRaisesRegex(ValueError, "timeout transition"):
            self.replay()

    def test_timeout_poll_gap(self):
        del self.controls[17:19]
        with self.assertRaisesRegex(ValueError, "missing polls"):
            self.replay()

    def test_false_confirmation_without_receipt(self):
        self.controls[-1][-1] = "success/success"
        with self.assertRaisesRegex(ValueError, "control order"):
            self.replay()

    def test_wrong_refusal_or_missing_audit(self):
        rows = tsv(ROOT / "postgres", "audit")
        with self.assertRaisesRegex(ValueError, "missing audit"):
            audit(rows[:-1])
        next(r for r in rows if r[1] == "c01-pull-blocked")[2] = "200"
        with self.assertRaisesRegex(ValueError, "audit binding"):
            audit(rows)


if __name__ == "__main__":
    unittest.main()
