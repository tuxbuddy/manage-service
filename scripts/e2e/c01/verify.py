"""Offline C01 audit. Do not infer execution from a task's current status."""
import argparse
from collections import Counter, defaultdict
import csv
from datetime import datetime, timezone
import gzip
from hashlib import sha256
import io
import json
from pathlib import Path
import re

import scope

ARCHIVE = Path(__file__).resolve().parents[3] / "docs/reports/c01"
MEMBERS = {"r1", "r2", "r3"}
WINDOWS = {"warmup": 120, "steady": 1800, "terminal-off": 120, "idle-terminal": 120,
           "recovery": 120, "burst": 60, "drain": 120}
ISSUED = Counter(warmup=60, steady=900, burst=30, **{"terminal-off": 60, "idle-terminal": 60})
PIN = "6ad229212d2270e9b99f62558748c9a9c1132b70"
BINARY = "2136bd0f5760d6e714a3832e940eff9075fc9f8621ac64d2f0d70d83a94f0018"
CONFIG = "03bb0d210641de3d0fbdaf9104c2172717f887055024e764d161f6f4617e6802"
LIMITS = {**{name: [2, "1280m"] for name in MEMBERS | {"db"}}, "cache": [1, "256m"],
          "load": [2, "768m"], "edge": [2, "512m"]}
MONITORS = {"notifications": [0.5, "128m"], "observer": [0.5, "512m"]}
LOAD_ARGS = ("-capacity -base http://edge:8080 -json-out /out/report.json -agents 1000 -setup-workers 12 "
             "-duration 30m -heartbeat-every 60s -metrics-every 15s -telemetry-every 30s -console-workers 16 "
             "-console-every 50ms -task-every 2s -bucket 10s").split()
# 历史 C01 证据在端口统一前录制，输入参数使用 18080；校验时接受旧归档和新口径。
LEGACY_LOAD_ARGS = [arg.replace("http://edge:8080", "http://edge:18080") for arg in LOAD_ARGS]
IMAGES = {
    "base": "alpine@sha256:b5ac4df5e99669dffdfe70f57cf3002dc86c84de66424814811c8c035428ed4a",
    "postgres": "postgres@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93",
    "mysql": "mysql@sha256:7dcddc01f13bab2f15cde676d44d01f61fc9f99fe7785e86196dfc07d358ae2b",
    "redis": "redis@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe",
}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def text(root, name):
    plain, packed = root / name, root / (name + ".gz")
    require(plain.is_file() != packed.is_file(), "missing or ambiguous " + name)
    return plain.read_text() if plain.is_file() else gzip.decompress(packed.read_bytes()).decode()


def tsv(root, key):
    return list(csv.reader(text(root, key + ".tsv").splitlines(), delimiter="\t"))


def table(root, name, fields):
    rows = csv.reader(text(root, name + ".csv").splitlines())
    require(next(rows) == fields.split(), name + " schema changed")
    return list(rows)


def micros(stamp):
    t = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
    return round((t if t.tzinfo else t.replace(tzinfo=timezone.utc)).timestamp() * 1e6)


def ms(value):
    return round(value / 1000, 3)


def unique(items):
    return all(n == 1 for n in Counter(items).values())


def verify_inputs(root, engine, report, observed=False):
    p = json.loads(text(root, "inputs.json"))
    require(p["b01"] == PIN and p["db"] == engine and p["smoke"] is False
            and p["app"] == BINARY and p["config"] == CONFIG and p["images"] == IMAGES,
            "mixed versions or smoke input")
    require(p["args"] in (LOAD_ARGS, LEGACY_LOAD_ARGS) and p["limits"] == (LIMITS | MONITORS if observed else LIMITS),
            "unexpected client options or resource limits")
    require(all(re.fullmatch(r"[a-f0-9]{64}", p[k]) for k in ("edge", "load")), "missing executable digest")
    db = text(root, "version.tsv").strip()
    require(("PostgreSQL 16.16" if engine == "postgres" else "8.0.46") in db, "wrong engine")
    s, params = report["setup"], report["params"]
    require(s["agents"] == s["registered"] == s["assignments"] == 1000
            and params["heartbeat"] == "1m0s" and params["task_targets"] == 10 and params["task"] == "2s"
            and params["metrics"] == "15s" and params["telemetry"] == "30s" and params["bucket"] == "10s"
            and params["workers"] == 16 and params["console"] == "50ms", "mixed workload")
    require([(w["name"], w["duration_ns"]) for w in report["windows"]]
            == [(label, sec * 10**9) for label, sec in WINDOWS.items()], "incomplete windows")
    return db


def take_over(leases, cut):
    """Bracket ownership from the reads on each side. A read is not an instantaneous clock."""
    killed, start, stopped = cut["name"], cut["start_us"], cut["stopped_us"]
    require(cut["exit_code"] == 137 and killed in MEMBERS and start <= stopped <= cut["confirmed_us"]
            and cut["holder"].split("-")[0] == killed, "missing process stop")
    by_name = defaultdict(list)
    for a, b, name, owner, generation, expires, updated in leases:
        begin, end, token = int(a), int(b), int(generation)
        require(begin <= end and owner.split("-")[0] in MEMBERS and token > 0, "invalid lease sample")
        rows = by_name[name]
        if rows:
            last = rows[-1]
            require(begin >= last[1] and token >= last[3]
                    and (token != last[3] or owner == last[2]), "reused fencing token or time reversal")
        rows.append((begin, end, owner, token, micros(expires), micros(updated)))
    require("repo-scheduler" in by_name, "no scheduler")
    observations = {}
    for name, rows in sorted(by_name.items()):
        before = [r for r in rows if r[1] <= start]
        after = [r for r in rows if r[0] >= stopped]
        require(before and after, "lease history missing")
        last = before[-1]
        row = observations[name] = dict(owner_before=last[2], token_before=last[3],
            final_owner=after[-1][2], final_token=after[-1][3], samples=len(rows))
        if name == "repo-scheduler":
            require(last[2:4] == (cut["holder"], cut["token"]) and start-last[1] <= 5_000_000
                    and last[4] > start and len(after) > 30, "not the active scheduler")
        if last[2].split("-")[0] != killed:
            continue
        change = next((i for i, sample in enumerate(after) if sample[2] != last[2]), None)
        require(change is not None, "no new lease owner")
        first = after[change]
        prior = after[change-1] if change else last
        require(first[3] == last[3] + 1 and all(r[2].split("-")[0] != killed for r in after[change:]),
                "invalid holder transition")
        require(first[5] >= prior[4] and first[5] <= first[1]+1000, "lease advanced before expiry or after read")
        require(max(0, prior[0] - stopped) <= first[1] - start, "invalid takeover interval")
        row.update(next_owner=first[2], next_token=first[3], old_expiry_ms=ms(prior[4]-start),
                   takeover_bounds_ms=[ms(max(0, prior[0]-stopped)), ms(first[1]-start)],
                   first_seen_ms=ms(first[1]-start), updated_ms=ms(first[5]-start))
    return observations


def observe_client(rows, cut, steady):
    start, stopped = cut["start_us"], cut["stopped_us"]
    seq = [(int(a), int(b), int(status), replica) for a, b, status, replica in rows]
    require(seq and all(a <= b and (s != 200 or m in MEMBERS) for a, b, s, m in seq)
            and all(0 <= y[0] - x[1] < 500_000 for x, y in zip(seq, seq[1:])), "client sampling gap")
    require(seq[0][0] < steady and seq[-1][1] >= steady + 1800_000_000, "client timeline incomplete")
    near = [r for r in seq if start - 5_000_000 <= r[0] <= stopped + 5_000_000]
    left = [r for r in near if r[1] <= start and r[2] == 200]
    right = [r for r in near if r[0] >= stopped and r[2] == 200]
    require({r[3] for r in left} == MEMBERS and {r[3] for r in right} == MEMBERS - {cut["name"]},
            "no observed traffic shift")
    require(all(r[3] != cut["name"] for r in seq if r[2] == 200 and r[0] >= stopped), "stopped member returned")
    good = [r for r in near if r[2] == 200]
    return dict(probes=len(seq), status=dict(Counter(str(r[2]) for r in seq)),
                near=len(near), near_status=dict(Counter(str(r[2]) for r in near)),
                first_success_after_stop_ms=ms(right[0][1]-stopped),
                max_success_gap_near_ms=ms(max(y[1]-x[1] for x, y in zip(good, good[1:]))),
                before=dict(Counter(r[3] for r in left)), after=dict(Counter(r[3] for r in right)))


def edge_status(rows, cut, windows=None):
    intervals, faults, flags = defaultdict(list), Counter(), defaultdict(list)
    ranges = [(micros(w["start"]), micros(w["start"]) + w["wall_ns"] // 1000, w["name"])
              for w in (windows or ())]
    require(all(a[1] <= b[0] for a, b in zip(ranges, ranges[1:])), "overlapping client windows")
    grouped = {k: Counter() for _, _, k in ranges}
    grouped["outside"] = Counter()
    for when, name, event, value, *extra in rows:
        at = int(when) * 1000
        require(name in MEMBERS or (name == "-" and event == "no-backend"), "bad edge member")
        if event == "interval":
            intervals[name].append((at, int(value), int(extra[0])))
        elif event == "health":
            flags[name].append((at, value))
        else:
            require(event in ("transport", "no-backend", "upstream"), "unknown edge event")
            if event == "upstream":
                require(windows and name in MEMBERS and 400 <= int(value) <= 599, "invalid upstream status")
            key = event + ":" + value
            faults[key] += 1
            # An edge response covers every consumer, including the deliberate
            # conflict probe. Do not subtract these from client-side failures.
            group = next((k for start, end, k in ranges if start <= at < end), "outside")
            grouped[group][key] += 1
    require(set(intervals) == set(flags) == MEMBERS, "missing LB member")
    volumes = {}
    for name, series in sorted(intervals.items()):
        old = sum(n for t, n, _ in series if t < cut["start_us"])
        new = sum(n for t, n, _ in series if t > cut["stopped_us"] + 2_000_000)
        require(old > 0 and ((new == 0) == (name == cut["name"])), "unexpected LB routing")
        volumes[name] = dict(requests=sum(x[1] for x in series), failed=sum(x[2] for x in series),
                             before=old, after_grace=new)
    lost = flags[cut["name"]]
    require(lost[0][1] == "true" and lost[-1][1] == "false" and lost[-1][0] >= cut["start_us"] - 1000,
            "missing LB withdrawal")
    result = dict(withdrawal_from_start_ms=ms(lost[-1][0]-cut["start_us"]), events=dict(faults), volumes=volumes)
    if windows:
        result["events_by_window"] = {k: dict(v) for k, v in grouped.items()}
    return result


def metrics(root, cut, steady):
    out = {}
    for name in sorted(MEMBERS):
        data = table(root, name, "at_us available audit_depth dropped_total rss_bytes accepted duplicate stale")
        require(all(0 < int(b[0])-int(a[0]) <= 10_000_000 for a, b in zip(data, data[1:])), "metrics gap")
        require(all(r[1] in ("0", "1") and (r[1] != "0" or not any(r[2:])) for r in data), "invalid missing data")
        rows = [tuple(map(int, r)) for r in data if r[1] == "1"]
        samples = [r for r in rows if steady <= r[0] < steady+1800_000_000]
        require(samples and rows[0][0] < steady and min(r[4] for r in rows) > 0, "empty RSS")
        require((rows[-1][0] < cut["stopped_us"]) == (name == cut["name"])
                and (name == cut["name"] or rows[-1][0] >= steady + 1800_000_000), "member did not stay down")
        missing = sum(r[1] == "0" and (name != cut["name"] or int(r[0]) < cut["start_us"]) for r in data)
        out[name] = dict(samples=len(rows), unavailable=len(data)-len(rows), unexpected_missing=missing,
            steady_samples=len(samples), peak_steady_mib=round(max(r[4] for r in samples)/2**20, 2),
            audit_peak=max(r[2] for r in rows), last_depth=rows[-1][2], dropped=max(r[3] for r in rows),
            accepted_last=rows[-1][5], duplicate_last=rows[-1][6], stale_last=rows[-1][7])
    return out


def controls(rows, cut):
    events = [(int(at), event, tuple(map(int, v[:-1])), v[-1]) for at, event, *v in rows]
    require(all(y[0] >= x[0] for x, y in zip(events, events[1:])), "control event order")
    fixed = [e for e in events if e[1] != "wait"]
    expected = ["failed", "result", "initial", "late", "blocked", "pre-late", "result", "post-late",
                "retry", "result", "post-retry"]
    require([e[1] for e in fixed] == expected, "control path incomplete")
    failed, late, retry = (fixed[i][2] for i in (0, 3, 8))
    require(failed[1] == late[1] == 1 and retry[1] == 2
            and len({failed[0], late[0], retry[0]}) == len({failed[3], late[3], retry[3]}) == 3
            and failed[2] == late[2] == retry[2], "incorrect retry generation")
    require([r[2] for r in fixed] == [failed]*3 + [late]*5 + [retry]*3, "wrong control task")
    require([r[-1] for r in fixed[:4]] == ["received", "failed", "failed/failed", "received"]
            and fixed[4][-1] in ("HTTP 409", "business code 1005")
            and [r[-1] for r in fixed[5:]] == ["unknown/unknown", "success", "success/success",
                                              "received", "success", "success/success"], "control response")
    wait = [e for e in events if e[1] == "wait"]
    require(wait and all(e[2] == late and cut["stopped_us"] < e[0] <= fixed[4][0] for e in wait)
            and wait[-1][-1] == "unknown/unknown" and fixed[3][0] < cut["start_us"]
            and wait[-1][0] - fixed[3][0] >= 649_000_000, "late result never unknown")
    return dict(failed=failed, late=late, retry=retry, unknown_observed_ms=ms(wait[-1][0]-fixed[3][0]),
                refused=fixed[4][-1], late_window=[fixed[3][0], cut["start_us"]],
                retry_window=[fixed[8][0], fixed[9][0]])


def balance(ledger, sql, audits, observations, inflight, held, resumed, cut, tests, windows=None):
    """Compare every key with multiplicity. Never collapse a duplicate into a successful retry."""
    created, acknowledgements = ledger["created"], ledger["receipts"]
    require(re.fullmatch(r"perf1000-[a-f0-9]+", ledger["run"]), "invalid run")
    if windows:
        skipped = scope.check_dispatch(created, ledger["run"], ISSUED, windows)
    else:
        require(Counter(t["phase"] for t in created) == ISSUED, "incomplete creation schedule")
    confirmed = [t for t in created if t["task_id"]] if windows else created
    requests = Counter(t["request_id"] for t in created)
    require(unique(t["task_id"] for t in confirmed) and unique(t["request_id"] for t in created)
            and all(t["task_id"] > 0 and t["attempt_id"] == 1 for t in confirmed)
            and all(t["request_id"].startswith(ledger["run"] + "-") and min(t["agents"]) > 0
                    and len(t["agents"]) == len(set(t["agents"])) == 10 for t in created),
            "creation identity collision")
    ordinary = Counter((t["task_id"], t["attempt_id"], a) for t in confirmed for a in t["agents"])
    require(min(a for _, _, a in ordinary) > 0, "invalid node")
    specials = {tests[name]: name for name in ("failed", "late", "retry")}
    require(len(specials) == 3 and not ({x[0] for x in specials} & {t["task_id"] for t in created}),
            "control task collided with normal load")
    expected = ordinary + Counter(k[:3] for k in specials)
    targets, unfinished = Counter(), 0
    for task, attempt, task_state, target, agent, ta, status, leased, finished in sql:
        key = tuple(map(int, (task, attempt, agent, target)))
        targets[key] += 1
        expected_state = "failed" if key == tests["failed"] else "success"
        if not (attempt == ta and task_state == status == expected_state and leased == finished == "1"):
            unfinished += 1
    observed = Counter(k[:3] for k in targets.elements())
    regular_targets = Counter(k for k in targets.elements() if k not in specials)
    callbacks = Counter((r["task_id"], r["attempt_id"], r["agent_id"], r["target_id"])
                        for r in acknowledgements)
    real = [tuple(map(int, r)) for r in observations]
    effects = Counter(r[1:] for r in real)
    wanted = regular_targets + Counter([tests["late"], tests["retry"]])
    pending = Counter(tuple(map(int, r[:4])) for r in inflight)
    held_key = held[1:]
    require(held in real and held_key in regular_targets and pending[held_key] == 1
            and held[0] < cut["start_us"] <= cut["stopped_us"] <= resumed
            and resumed-held[0] < 20_000_000 and pending[tests["late"]] == 1
            and all(r[-1] in ("sent", "running") for r in inflight if tuple(map(int, r[:4])) in (held_key, tests["late"])),
            "no held effect spanning the cut")
    require(all(t["phase"] == "steady" for t in created if t["task_id"] == held_key[0]), "wrong held phase")
    for name in ("late", "retry"):
        a, b = tests[name + "_window"]
        require(all(a <= r[0] <= b for r in real if r[1:] == tests[name]), "effect outside control window")
    control_audit, logged = {}, Counter()
    bad_audit = 0
    for ident, request, status, action, actor in audits:
        if request.startswith("c01-"):
            require(request not in control_audit, "duplicate control audit")
            control_audit[request] = [status, action, actor]
        else:
            logged[request] += 1
            bad_audit += int([status, action, actor] != ["200", "ops.create", "user"])
    require(unique(int(r[0]) for r in audits), "duplicate audit row ID")
    required = {"failed": ("200", "ops.create"), "late": ("200", "ops.create"),
                "blocked": ("409", "ops.retry"), "retry": ("200", "ops.retry"),
                "pre-late": ("200", ""), "post-late": ("200", "")}
    require(set(control_audit) == {"c01-"+k for k in required}, "incomplete control audit")
    for label, (status, action) in required.items():
        code, actual, actor = control_audit["c01-"+label]
        require(code == status and actor == "user" and (actual == action or (not action and actual == "NULL")),
                "control audit response mismatch")
    problems = dict(missing_target=sum((expected-observed).values()), excess_target=sum((observed-expected).values()),
        wrong_target_id=int(not unique(k[3] for k in targets.elements()) or any(k[3] <= 0 for k in targets)),
        missing_control=sum(int(targets[k] != 1) for k in specials), unfinished=unfinished,
        missing_callback=sum((regular_targets-callbacks).values()),
        extra_callback=sum((callbacks-regular_targets).values()),
        rejected=sum(row["accepted"] is not True for row in acknowledgements),
        missing_effect=sum((wanted-effects).values()), extra_effect=sum((effects-wanted).values()),
        duplicate_effect=sum(n-1 for n in effects.values()),
        repeated_request_effect=sum(n-1 for n in Counter(k[:3] for k in effects.elements()).values()),
        failed_before_effect=effects[tests["failed"]], missing_audit=sum((requests-logged).values()),
        extra_audit=sum((logged-requests).values()), invalid_audit=bad_audit,
        orphan_inflight=sum((pending-targets).values()), missing_inflight_effect=sum((pending-effects).values()))
    extra = {}
    if windows:
        view = scope.inspect(created, sql, audits, pending, effects, acknowledgements, specials, tests["late"], skipped)
        problems.update(skipped_creates=skipped, unconfirmed_creates=len(created)-len(confirmed),
                        unresolved_inflight=len(view["switch"]["unresolved"]))
        extra["breakdown"] = view
    return dict(tasks=len(created), load_targets=sum(regular_targets.values()), receipts=len(acknowledgements),
        load_audits=sum(logged.values()), effects_including_controls=len(real),
        inflight=sum(pending.values()), inflight_states=dict(Counter(r[-1] for r in inflight)),
        held_key=list(held_key), hold_ms=ms(resumed-held[0]), controls=control_audit,
        discrepancies=problems, reconciled=not any(problems.values()), **extra)


def phase(w):
    rows = {r["class"]: r for r in w["classes"]}
    require(len(rows) == len(w["classes"]) and w["wall_ns"] >= w["duration_ns"], "ambiguous window")
    requests = sum(row["requests"] for row in rows.values())
    require(requests > 0 and requests == sum(r["requests"] for r in w["curve"]), "missing time buckets")
    for name, row in rows.items():
        require(sum(r["requests_by_class"].get(name, 0) for r in w["curve"]) == row["requests"]
                and sum((r.get("errors") or {}).get(name, 0) for r in w["curve"]) == row["errors"],
                "inconsistent request or error series")
    if w["name"] == "steady":
        for key, count in (("ingest/heartbeat", 30000), ("ingest/metrics", 120000), ("ingest/telemetry", 60000),
                           ("dispatch/pull", 30000), ("dispatch/create", 900)):
            require(rows[key]["requests"] == count, "incomplete steady offered load")
    valid = [r for r in rows.values() if r["requests"] > r["errors"]]
    require(valid and all(0 <= r["errors"] <= r["requests"] and r["timeouts"] <= r["errors"]
                          and r["http_429"] <= r["errors"] for r in rows.values()), "invalid error counts")
    worst = max(valid, key=lambda r: r["p99_ns"])
    fresh = w["freshness"]
    return dict(requests=requests, errors=sum(r["errors"] for r in rows.values()),
        timeouts=sum(r["timeouts"] for r in rows.values()), limited=sum(r["http_429"] for r in rows.values()),
        highest_p99=worst["class"], success_p99_ms=round(worst["p99_ns"]/1e6, 3),
        without_success=[r["class"] for r in rows.values() if r["requests"] and r not in valid],
        failure_buckets=[dict(seconds=r["seconds"], errors=r["errors"]) for r in w["curve"] if r.get("errors")],
        distinct_agents=fresh["agents"], age_max_s=fresh["max_age_ns"]/1e9, over_180s=fresh["last_seen_over_180s"])


def analyze(root, engine):
    report = json.loads(text(root, "report.json"))
    observed = any(root.glob("observer.json*")) or any(root.glob("notifications.tsv*"))
    version = verify_inputs(root, engine, report, observed)
    cut = json.loads(text(root, "cut.json"))
    steady = micros(report["windows"][1]["start"])
    require(steady + 179_000_000 <= cut["start_us"] < cut["stopped_us"] < steady + 240_000_000,
            "cut not in steady")
    guard = controls(table(root, "controls", "at_us event task attempt agent target status"), cut)
    ledger = balance(report["tasks"], tsv(root, "tasks"), tsv(root, "audit"), tsv(root, "effects"),
                     tsv(root, "inflight"), tuple(map(int, text(root, "held").split())),
                     int(text(root, "resumed")), cut, guard, report["windows"] if observed else None)
    leases = take_over(tsv(root, "leases"), cut)
    probes = observe_client(table(root, "availability", "start_us end_us status replica"), cut, steady)
    edge = edge_status(tsv(root, "edge"), cut, report["windows"] if observed else None)
    processes = metrics(root, cut, steady)
    windows = {w["name"]: phase(w) for w in report["windows"]}
    totals = Counter()
    for w in report["windows"]:
        for record in w["classes"]:
            totals[record["class"]] += record["requests"]
    require(totals["dispatch/create"] == ledger["tasks"] and totals["dispatch/result"] == ledger["receipts"],
            "dispatch requests not covered by ledger")
    redis = dict(s.split(":", 1) for s in text(root, "redis.txt").splitlines() if ":" in s)
    require(redis.get("rejected_connections") == redis.get("evicted_keys") == "0", "cache losses")
    result = dict(engine=engine, version=version, cut=cut, kill_command_ms=ms(cut["stopped_us"]-cut["start_us"]),
        after_steady_ms=ms(cut["start_us"]-steady), leases=leases, client=probes, edge=edge, processes=processes,
        controls=guard, reconciliation=ledger, phases=windows, requests=sum(totals.values()))
    if observed:
        from alert_review import inspect
        result["monitoring"] = inspect(json.loads(text(root, "observer.json")),
                                       tsv(root, "notifications"), cut, steady)
    return result


def endpoints(root):
    stream = io.StringIO()
    rows = csv.writer(stream, lineterminator="\n")
    rows.writerow(["phase", "class", "requests", "errors", "timeouts", "http_429", "success_qps",
                   "error_fraction", "success_p50_ms", "success_p95_ms", "success_p99_ms"])
    for w in json.loads(text(root, "report.json"))["windows"]:
        for r in w["classes"]:
            if r["requests"] == 0:
                continue
            latency = [round(r[k+"_ns"]/1e6, 6) if r["requests"] > r["errors"] else ""
                       for k in ("p50", "p95", "p99")]
            rows.writerow([w["name"], r["class"], r["requests"], r["errors"], r["timeouts"], r["http_429"],
                           round(r["success_qps"], 4), round(r["errors"]/r["requests"], 9), *latency])
    return stream.getvalue()


def archive_key(folder, engine, prefix, extras=frozenset()):
    index = json.loads((folder / "index.json").read_text())
    require(index["name"] == prefix + engine and index["source"] == text(folder, "environment.txt").splitlines()[-1]
            and all(re.fullmatch("[a-f0-9]{40}", index[key]) for key in ("head", "source"))
            and re.fullmatch("sha256:[a-f0-9]{64}", index["digest"]),
            "wrong environment record")
    manifest = json.loads(text(folder, "inputs.json"))
    expected = index["files"]
    generated = {"index.json", "summary.json"} | extras
    require({p.name.removesuffix(".gz") for p in folder.iterdir() if p.name not in generated}
            == set(expected), "unindexed evidence")
    for name, digest in expected.items():
        require(Path(name).name == name and sha256(text(folder, name).encode()).hexdigest() == digest,
                "archive drift " + name)
    return index["run"], index["head"], index["source"], manifest["load"], manifest["edge"]


def check_archive(root=ARCHIVE):
    results = {}
    runs = set()
    for engine in ("mysql", "postgres"):
        folder = root / engine
        runs.add(archive_key(folder, engine, "c01-", {"endpoints.csv"}))
        result = analyze(folder, engine)
        require(text(folder, "endpoints.csv") == endpoints(folder), "endpoint table changed")
        require(json.loads(json.dumps(result)) == json.loads((folder / "summary.json").read_text()),
                "different summary")
        require(("monitoring" in result) == (root.name == "observed"), "wrong monitoring scope")
        ledger = result["reconciliation"]
        if root.name == "observed":
            # The second run is a retained counterexample. Check scope and
            # polarity, not just equality between a re-render and its JSON.
            require(not ledger["reconciled"] and ledger["breakdown"]["switch"]["reconciled"],
                    "changed scope of the recorded burst failures")
        else:
            require(ledger["reconciled"], "unreconciled baseline ledger")
        results[engine] = result
    require(len(runs) == 1, "database trials from different builds or runs")
    return results


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--trial", type=Path, help="directory containing an uncompressed full run")
    parser.add_argument("--db", choices=("mysql", "postgres"))
    args = parser.parse_args()
    require(bool(args.trial) == bool(args.db), "provide both --trial and --db or neither")
    if args.trial:
        result = analyze(args.trial, args.db)
        print(json.dumps(result, indent=2))
        if not result["reconciliation"]["reconciled"]:
            raise SystemExit("unreconciled run, inspect the breakdown and discrepancies")
    else:
        for root in (ARCHIVE, ARCHIVE / "observed"):
            for name, data in check_archive(root).items():
                ledger = data["reconciliation"]
                print(root.name, name, "whole run reconciled", ledger["reconciled"],
                      "switch reconciled", ledger.get("breakdown", {}).get("switch", {}).get("reconciled",
                                                                                              ledger["reconciled"]),
                      "takeover ms", data["leases"]["repo-scheduler"]["takeover_bounds_ms"],
                      "no observed audit backlog", data.get("monitoring", {}).get("no_observed_backlog", "unmeasured"))
