"""Offline validation of the optional, isolated C01 notification experiment."""
from collections import defaultdict
import re

import monitor

BACKLOG = {"AuditBacklog", "AuditDrop"}
DOWN = "ReplicaUnavailable"
MEMBERS = {"r1:8080", "r2:8080", "r3:8080"}
DEPTH = "app_audit_queue_depth"
DROP = "app_audit_queue_dropped_total"
CONTROL = "edge:18081"
MAX_SCRAPE_GAP = 7500


def require(ok, message):
    if not ok:
        raise ValueError(message)


def max_gap(times, start, end):
    points = [start, *[v for v in times if start <= v < end], end]
    return max(b - a for a, b in zip(points, points[1:]))


def inspect(record, notifications, cut, steady_us):
    expected_inputs = monitor.inputs()
    # 历史 C01 归档的 Prometheus 配置哈希（端口统一前为 18080）；新抓取仍要求当前哈希。
    legacy_inputs = {**expected_inputs, "configs": {**expected_inputs["configs"],
                                                   "prometheus.yml": "12ea9c8962f27b5fee829dfba82a6ba282496bb6a17c397bf1f208a76b64dbe8"}}
    require(record["inputs"] in (expected_inputs, legacy_inputs), "observer input drift")
    rules = record["rules"]
    require(len(rules) == 3 and {r["name"]: (r["health"], r["duration"]) for r in rules} ==
            {"AuditBacklog": ("ok", 10), "AuditDrop": ("ok", 0), DOWN: ("ok", 10)}, "unhealthy rules")
    start = steady_us // 1000
    end = start + 1_800_000
    killed = cut["name"] + ":8080"
    kill, stopped = cut["start_us"] // 1000, cut["stopped_us"] // 1000
    require(killed in MEMBERS and start < kill <= stopped < end, "invalid cut")

    metrics, alerts, errors = {}, defaultdict(list), {}
    observer = {}
    labels = {}
    for row in record["series"]:
        fields = row["metric"]
        kind, job, raw_target = (fields[k] for k in ("__name__", "job", "instance"))
        # 历史归档使用 18080；统一校验口径后按 8080 归并。
        target = raw_target.replace(":18080", ":8080")
        if job == "replicas" and target in MEMBERS:
            labels.setdefault(target, raw_target)
        values = [(round(at * 1000), float(v)) for at, v in row["values"]]
        require(values and all(0 <= v < 1e12 for _, v in values)
                and all(a[0] < b[0] for a, b in zip(values, values[1:])), "invalid sample sequence")
        times = [(at, v) for at, v in values if start <= at < end]
        if job == "observer":
            require(target == "127.0.0.1:9090" and (kind.startswith("prometheus_") or kind == "up")
                    and kind not in observer and times, "missing or repeated self-monitor")
            observer[kind] = dict(times)
            if kind != "up":
                errors[kind] = max(v for _, v in times)
            continue
        require((job == "replicas" and target in MEMBERS) or
                (job == "control" and target == CONTROL), "unrecognized target")
        if kind == "ALERTS":
            require(fields["alertname"] in BACKLOG | {DOWN} and fields["alertstate"] in ("pending", "firing")
                    and all(v == 1 for _, v in times), "malformed alert series")
            if fields["alertstate"] == "firing":
                alerts[(target, fields["alertname"])].extend(t for t, v in times if v == 1)
        else:
            require(kind in {"up", DEPTH, DROP} and (target, kind) not in metrics, "unexpected metric")
            metrics[target, kind] = dict(times)

    fired = defaultdict(list)
    for at, job, raw_target, name, status, since in notifications:
        target = raw_target.replace(":18080", ":8080")
        require((job == "replicas" and target in MEMBERS) or
                (job == "control" and target == CONTROL), "mixed notifications")
        require(name in BACKLOG | {DOWN} and status in ("firing", "resolved")
                and re.fullmatch(r"\d+", at) and 0 < int(since) <= int(at), "invalid notification")
        if status == "firing" and start <= int(at) < end:
            fired[target, name].append(int(at))

    fixture = metrics.get((CONTROL, "up"), {})
    require(fixture and set(fixture.values()) == {1}
            and max_gap(fixture, start, end) <= MAX_SCRAPE_GAP, "control scrape gap")
    for metric, expected in ((DEPTH, 1024), (DROP, 1)):
        data = metrics.get((CONTROL, metric), {})
        require(data.keys() == fixture.keys() and set(data.values()) == {expected}, "invalid control value")
    control = {}
    for name in sorted(BACKLOG):
        key = CONTROL, name
        received = sorted(fired[key])
        require(max_gap(sorted(alerts[key]), start, end) <= MAX_SCRAPE_GAP
                and received and max_gap(received, start, end) <= 90_000,
                "no continuous positive control")
        control[name] = dict(firing_samples=len(alerts[key]), received=len(received),
                             max_gap_ms=max_gap(received, start, end))
    notices = sorted(fired[killed, DOWN])
    require(alerts[killed, DOWN] and notices and kill <= min(alerts[killed, DOWN]) <= notices[0],
            "stopped replica did not produce a distinct alert")
    result = {}
    for target in sorted(MEMBERS):
        live_until = kill if target == killed else end
        up = metrics.get((target, "up"), {})
        require(up and set(up.values()) <= {1, 0}, "missing target availability")
        depth, dropped = metrics.get((target, DEPTH), {}), metrics.get((target, DROP), {})
        require(depth and depth.keys() == dropped.keys() and all(up.get(t) == 1 for t in depth),
                "queue metrics missing or present while down")
        if target == killed:
            require(any(t >= stopped and v == 0 for t, v in up.items())
                    and not any(t > stopped for t in depth), "stopped replica kept reporting")
        live = {t: v for t, v in depth.items() if t < live_until}
        require(live, "no live queue data")
        result[labels.get(target, target)] = dict(samples=len(live), scrape_gap_ms=max_gap(live, start, live_until),
            missed_queue_readings=sum(t < live_until and v == 1 and t not in live for t, v in up.items()),
            unexpected_down=sum(t < live_until and v == 0 for t, v in up.items()),
            peak_depth=max(live.values()), dropped_total=max(dropped[t] for t in live),
            backlog_firing_samples=sum(len(alerts[target, name]) for name in BACKLOG),
            backlog_notifications=sum(len(fired[target, name]) for name in BACKLOG))
    required = {"prometheus_rule_evaluation_failures_total", "prometheus_rule_group_iterations_missed_total"}
    self_up = observer.get("up", {})
    self_gap = max_gap(self_up, start, end)
    complete = (required <= errors.keys() and not any(errors.values())
                and self_gap <= MAX_SCRAPE_GAP and set(self_up.values()) == {1}
                and all(observer[key].keys() == self_up.keys() for key in required)
                and all(r["scrape_gap_ms"] <= MAX_SCRAPE_GAP and not r["unexpected_down"]
                        and not r["missed_queue_readings"] for r in result.values()))
    quiet = all(not (r["backlog_firing_samples"] or r["backlog_notifications"]
                     or r["dropped_total"] or r["peak_depth"] >= 1024) for r in result.values())
    return dict(control=control, down_notice_ms=notices[0] - kill, observer_counters=errors,
                observer_gap_ms=self_gap, observer_samples=len(self_up),
                replicas=result, complete=complete, no_observed_backlog=complete and quiet)
