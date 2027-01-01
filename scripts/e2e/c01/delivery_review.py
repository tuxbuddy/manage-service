"""Replay the three isolated delivery controls. Preserve unconfirmed outcomes."""
import argparse
from collections import Counter
import json
from pathlib import Path
import re

from verify import (ARCHIVE, BINARY, CONFIG, IMAGES, LIMITS, MEMBERS, PIN, archive_key,
                    ms, require, table, take_over, text, tsv, unique)

ROOT = ARCHIVE / "delivery"
ARGS = ("-capacity -base http://edge:8080 -json-out /out/report.json -agents 12 -setup-workers 4 "
        "-duration 12s -heartbeat-every 4s -metrics-every 2s -telemetry-every 4s -console-workers 1 "
        "-console-every 50ms -task-every 2s -bucket 2s").split()
LEGACY_ARGS = [arg.replace("http://edge:8080", "http://edge:18080") for arg in ARGS]
PENDING, UNKNOWN, SUCCESS = "pending/sent", "unknown/unknown", "success/success"
CATEGORIES = ("lost-create", "lost-pull", "lost-result")


def identities(requests, sql, inflight):
    """Resolve the dropped creation by request in the stored test payload, never by row order."""
    names = {}
    for task, attempt, action, raw in requests:
        payload = json.loads(raw)
        label = payload["request"].removeprefix("c01-")
        require(action == "config_fetch" and label in CATEGORIES and attempt == "1" and
                payload == {"request": "c01-" + label, "simulation": "delivery"}, "wrong request binding")
        names[int(task)] = label
    require(len(requests) == len(names) == len(sql) == 3 and set(names.values()) == set(CATEGORIES),
            "duplicate or missing case")
    keys, final = {}, {}
    for task, attempt, parent, target, agent, ta, state, leased, finished in sql:
        label = names[int(task)]
        expected = "unknown" if label == "lost-pull" else "success"
        key = tuple(map(int, (task, attempt, agent, target)))
        require(min(key) > 0 and leased == finished == attempt == ta == "1"
                and parent == state == expected, "unexpected SQL identity or outcome")
        keys[label] = key
        final[label] = state
    require(len(keys) == 3 and all(unique(k[i] for k in keys.values()) for i in (2, 3)),
            "expected distinct agents and targets")
    require(Counter((tuple(map(int, row[:4])), row[4]) for row in inflight) ==
            Counter((keys[k], "sent") for k in ("lost-pull", "lost-result")), "invalid pre-stop cohort")
    return keys, final


def audit(rows):
    expected = {k: ("200", "ops.create") for k in CATEGORIES}
    expected.update({k + "-blocked": ("409", "ops.retry") for k in ("pull", "receipt")})
    expected.update({k: ("200", "") for k in ("create-confirm", "pull-reconcile", "receipt-reconcile",
                                            "pull-final", "receipt-final")})
    ids = {}
    for ident, request, status, action, actor in rows:
        name = request.removeprefix("c01-")
        require(request == "c01-" + name and expected.get(name) == (status, "" if action == "NULL" else action)
                and actor == "user" and int(ident) > 0, "missing or inconsistent audit binding")
        ids[name] = int(ident)
    require(len(rows) == len(ids) == len(expected) and unique(ids.values()), "duplicate or missing audit")
    return ids


def trace(rows, keys, effects, cut):
    create, pull, result = (keys[k] for k in CATEGORIES)
    omitted = (0, 0, create[2], 0)
    before = [
        ("create-response-omitted", omitted, "HTTP 200"), ("lost-create-received", create, "received"),
        ("result", create, "success"), ("create-confirm", create, SUCCESS),
        ("lost-pull", pull, "created"), ("pull-response-omitted", pull, "HTTP 200"),
        ("lost-result", result, "created"), ("lost-result-received", result, "received"),
        ("result-withheld", result, "not sent"), ("pull-initial", pull, PENDING),
        ("receipt-initial", result, PENDING), ("pull-120s", pull, PENDING), ("receipt-120s", result, PENDING),
    ]
    after = [
        ("pull-blocked", pull, "HTTP 409"), ("receipt-blocked", result, "HTTP 409"),
        ("pull-reconcile", pull, UNKNOWN), ("receipt-reconcile", result, UNKNOWN),
        ("result", result, "success"), ("receipt-final", result, SUCCESS), ("pull-final", pull, UNKNOWN),
    ]
    events = [(name, tuple(map(int, identity)), status) for _, name, *identity, status in rows]
    times = [int(r[0]) for r in rows]
    require(events[:len(before)] == before and events[-len(after):] == after
            and times == sorted(times), "control order, identity or result mismatch")
    start, stopped = cut["start_us"], cut["stopped_us"]
    require(times[10] < start and start-times[10] < 5_000_000
            and 120_000_000 <= times[11]-stopped < 130_000_000, "missing post-stop sample")
    recorded = [tuple(map(int, r)) for r in effects]
    require(Counter(r[1:] for r in recorded) == Counter([create, result]), "missing or extra simulated effect")
    for at, *identity in recorded:
        low, high = (1, 2) if tuple(identity) == create else (7, 8)
        require(times[low] <= at <= times[high] < start, "execution outside its delivery interval")

    # Check both members in each polling cycle. Their first unknown observations
    # need not fall in the same cycle. The observations are not exact expiry times.
    waiting = events[len(before):-len(after)]
    require(len(waiting) >= 4 and len(waiting) % 2 == 0, "missing timeout polls")
    bounds = {}
    for offset, (name, key) in enumerate((("pull", pull), ("receipt", result))):
        series = waiting[offset::2]
        sampled = times[len(before)+offset:-len(after):2]
        states = [r[2] for r in series]
        require(all(n == name+"-wait" and k == key for n, k, _ in series)
                and states[0] == PENDING and states[-1] == UNKNOWN and
                states == [PENDING] * states.count(PENDING) + [UNKNOWN] * states.count(UNKNOWN),
                "invalid timeout transition")
        i = states.index(UNKNOWN)
        require(650_000_000 <= sampled[0]-stopped <= 660_000_000
                and sampled[i]-times[5 if offset == 0 else 7] >= 659_000_000
                and all(3_000_000 <= y-x <= 5_000_000 for x, y in zip(sampled, sampled[1:])),
                "premature expiry or missing polls")
        bounds[name] = [ms(at-start) for at in sampled[i-1:i+1]]
    return dict(poll_pairs=len(waiting)//2, last_sent_first_unknown_from_stop_ms=bounds,
                final_check_from_stop_ms=ms(times[-1]-start))


def analyze(root, db):
    p = json.loads(text(root, "inputs.json"))
    require(p["b01"] == PIN and p["db"] == db and p["smoke"] is True and p["delivery_control"] is True
            and p["args"] in (ARGS, LEGACY_ARGS) and p["app"] == BINARY and p["config"] == CONFIG
            and p["limits"] == LIMITS and p["images"] == IMAGES
            and all(re.fullmatch("[0-9a-f]{64}", p[k]) for k in ("edge", "load")), "different control inputs")
    require(("PostgreSQL 16.16" if db == "postgres" else "8.0.46") in text(root, "version.tsv")
            and "redis_version:7.4.12" in text(root, "redis.txt").splitlines(), "database or cache mismatch")
    cut = json.loads(text(root, "cut.json"))
    leases = take_over(tsv(root, "leases"), cut)
    health = [(int(t)*1000, r, state) for t, r, kind, state, *_ in tsv(root, "edge") if kind == "health"]
    require({r for t, r, state in health if t < cut["start_us"] and state == "true"} == MEMBERS and
            [(r, state) for t, r, state in health if t >= cut["start_us"]] == [(cut["name"], "false")],
            "unexpected replica health transition")
    keys, final = identities(tsv(root, "requests"), tsv(root, "tasks"), tsv(root, "inflight"))
    rows = table(root, "controls", "at_us event task attempt agent target status")
    effects = tsv(root, "effects")
    times = trace(rows, keys, effects, cut)
    counts = Counter(tuple(map(int, r[1:])) for r in effects)
    cases = {label: dict(key=list(key), effects=counts[key], final=final[label]) for label, key in keys.items()}
    return dict(cases=cases, audit_ids=audit(tsv(root, "audit")), timing=times, cut=cut, leases=leases,
                blocked_retries=sum(r[-1] == "HTTP 409" for r in rows),
                reconciled=all(x["final"] != "unknown" for x in cases.values()))


def check_archive(root=ROOT):
    result, runs = {}, set()
    for db in ("mysql", "postgres"):
        folder = root / db
        runs.add(archive_key(folder, db, "delivery-"))
        proof = analyze(folder, db)
        require(proof == json.loads(text(folder, "summary.json")) and not proof["reconciled"],
                "changed outcome of recorded delivery counterexample")
        result[db] = proof
    require(len(runs) == 1, "different delivery control runs")
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--trial", type=Path)
    parser.add_argument("--db", choices=("mysql", "postgres"))
    args = parser.parse_args()
    require(bool(args.trial) == bool(args.db), "provide both --trial and --db or neither")
    if args.trial:
        print(json.dumps(analyze(args.trial, args.db), indent=2))
    else:
        for engine, proof in check_archive().items():
            print(engine, "controlled outcomes", {k: v["final"] for k, v in proof["cases"].items()},
                  "all reconciled", proof["reconciled"])
