"""Positive control, sampler outages and separate replica-loss notifications."""
import unittest

import alert_review as audit
import monitor

START = 1800000000
CUT = START + 182
STOPPED = "r1:18080"


class Notifications(unittest.TestCase):
    def setUp(self):
        self.record = dict(inputs=monitor.inputs(),
                           rules=[dict(name=k, duration=v, health="ok") for k, v in
                                  (("AuditBacklog", 10), ("AuditDrop", 0), (audit.DOWN, 10))], series=[])
        self.notices = []
        self.cut = dict(start_us=CUT * 10**6, stopped_us=CUT * 10**6 + 200_000, name="r1")
        self.clock = range(START, START + 1800, 5)
        for name in ("prometheus_rule_evaluation_failures_total", "prometheus_rule_group_iterations_missed_total"):
            self.add("observer", "127.0.0.1:9090", name, 0)
        self.add("observer", "127.0.0.1:9090", "up", 1)
        for metric, value in (("up", 1), (audit.DEPTH, 1024), (audit.DROP, 1)):
            self.add("control", audit.CONTROL, metric, value)
        for instance in sorted(audit.MEMBERS):
            live = [t for t in self.clock if instance != STOPPED or t < CUT]
            self.add("replicas", instance, "up", 1)
            self.record["series"][-1]["values"] = [[t, str(int(t in live))] for t in self.clock]
            for metric in (audit.DEPTH, audit.DROP):
                self.add("replicas", instance, metric, 0, live)
        for label in sorted(audit.BACKLOG):
            self.add("control", "edge:18081", "ALERTS", 1, alertname=label, alertstate="firing")
            for t in range(START + 1, START + 1800, 60):
                self.send(t, "control", "edge:18081", label)
        self.add("replicas", STOPPED, "ALERTS", 1, [CUT + 17], alertname=audit.DOWN, alertstate="firing")
        self.send(CUT + 20, "replicas", STOPPED, audit.DOWN)

    def send(self, t, job, target, label):
        self.notices.append([str(t * 1000), job, target, label, "firing", str(t * 1000 - 1000)])

    def add(self, job, instance, kind, value, times=None, **labels):
        self.record["series"].append(dict(metric=dict(__name__=kind, job=job, instance=instance, **labels),
                                          values=[[t, str(value)] for t in (times or self.clock)]))

    def inspect(self):
        return audit.inspect(self.record, self.notices, self.cut, START * 10**6)

    def test_positive_controls_are_not_real_backlog(self):
        result = self.inspect()
        self.assertTrue(result["no_observed_backlog"])
        self.assertEqual(result["down_notice_ms"], 20000)
        self.assertEqual(result["replicas"][STOPPED]["samples"], 37)

    def test_silent_receiver(self):
        self.notices.pop(2)
        with self.assertRaisesRegex(ValueError, "continuous positive"):
            self.inspect()

    def test_real_notification_is_not_control(self):
        self.send(START + 50, "replicas", STOPPED, "AuditBacklog")
        self.assertFalse(self.inspect()["no_observed_backlog"])

    def test_failed_observer(self):
        self.record["series"][0]["values"][15][1] = "1"
        self.assertFalse(self.inspect()["complete"])

    def test_self_monitor_must_span_all_scrapes(self):
        del self.record["series"][0]["values"][101]
        self.assertFalse(self.inspect()["complete"])

    def test_receiver_alone_is_not_positive_control(self):
        row = next(row for row in self.record["series"]
                   if row["metric"]["job"] == "control" and row["metric"]["__name__"] == audit.DEPTH)
        row["values"][60][1] = "0"
        with self.assertRaisesRegex(ValueError, "invalid control value"):
            self.inspect()

    def test_silent_real_backlog(self):
        self.add("replicas", "r2:18080", "ALERTS", 1, [START + 30],
                 alertname="AuditBacklog", alertstate="firing")
        self.assertFalse(self.inspect()["no_observed_backlog"])

    def test_misordered_availability_signal(self):
        self.notices[-1][0] = str((CUT + 2) * 1000)
        self.notices[-1][-1] = str(CUT * 1000)
        with self.assertRaisesRegex(ValueError, "stopped replica"):
            self.inspect()

    def test_missing_data_is_not_zero(self):
        for row in self.record["series"]:
            m = row["metric"]
            if m["instance"] == "r3:18080" and m["__name__"] in (audit.DEPTH, audit.DROP):
                del row["values"][3:5]
        self.assertFalse(self.inspect()["no_observed_backlog"])

    def test_invalid_input_cannot_pass(self):
        self.record["inputs"]["configs"]["rules.yml"] = "different"
        with self.assertRaisesRegex(ValueError, "input"):
            self.inspect()

    def test_stopped_replica_must_alert(self):
        self.notices.pop()
        with self.assertRaisesRegex(ValueError, "stopped replica"):
            self.inspect()

    def test_mixed_labels(self):
        self.notices[0][1] = "replicas"
        with self.assertRaisesRegex(ValueError, "mixed notifications"):
            self.inspect()


if __name__ == "__main__":
    unittest.main()
