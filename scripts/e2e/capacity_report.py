#!/usr/bin/env python3
"""Read raw or gzip-compressed B01 outputs, reconcile all identities and check each phase."""
from collections import Counter
from datetime import datetime
import argparse
import csv
import gzip
import json
from pathlib import Path
import sys

from capacity import APP_SHA, CONFIG_SHA, IMAGES


def read(root, name):
    p = root / name
    if p.is_file():
        return p.read_text()
    return gzip.decompress((root / (name + ".gz")).read_bytes()).decode()


def reconcile(ledger, sql, audits, fanout):
    """Use multisets, including rejected and extra callbacks. Totals alone can mask lost targets."""
    created, receipts = ledger["created"], ledger["receipts"]
    ids = Counter((r["task_id"], r["attempt_id"]) for r in created)
    requests = Counter(r["request_id"] for r in created)
    expected = Counter((r["task_id"], r["attempt_id"], a) for r in created for a in r["agents"])
    stored, targets, target_ids = Counter(), Counter(), Counter()
    unfinished = 0
    for row in sql:
        tid, attempt, task_status, target, agent, target_attempt, status, leased, finished = row
        if target in ("", "NULL"):
            unfinished += 1
            continue
        key = (int(tid), int(attempt), int(agent))
        stored[key] += 1
        targets[key + (int(target),)] += 1
        target_ids[int(target)] += 1
        if (attempt != target_attempt or task_status != "success" or status != "success"
                or leased != "1" or finished != "1"):
            unfinished += 1
    got = Counter((r["task_id"], r["attempt_id"], r["agent_id"], r["target_id"]) for r in receipts)
    audit_ids, audited = Counter(), Counter()
    invalid = 0
    for audit_id, req, status, action, actor in audits:
        audit_ids[int(audit_id)] += 1
        audited[req] += 1
        if (status, action, actor) != ("200", "ops.create", "user"):
            invalid += 1
    errors = dict(
        empty=int(not created), bad_task=sum(n != 1 or min(x) < 1 for x, n in ids.items()),
        invalid_request=sum(n != 1 or not req.startswith(ledger["run"] + "-") for req, n in requests.items()),
        bad_fanout=sum(len(r["agents"]) != fanout or len(set(r["agents"])) != fanout for r in created),
        invalid_agent=sum(a <= 0 for _, _, a in expected),
        bad_target_id=sum(t <= 0 or n != 1 for t, n in target_ids.items()), unfinished=unfinished,
        missing_target=sum((expected - stored).values()), extra_target=sum((stored - expected).values()),
        missing_receipt=sum((targets - got).values()), extra_receipt=sum((got - targets).values()),
        duplicate_receipt=sum(n - 1 for n in got.values()), rejected=sum(r["accepted"] is not True for r in receipts),
        invalid_audit=invalid, bad_audit_id=sum(t <= 0 or n != 1 for t, n in audit_ids.items()),
        missing_audit=sum((requests - audited).values()), extra_audit=sum((audited - requests).values()))
    return dict(tasks=len(created), expected=sum(expected.values()), targets=sum(stored.values()),
                receipts=len(receipts), audits=sum(audited.values()), errors=errors, ok=not any(errors.values()))


def phase(window, agents):
    rows = {r["class"]: r for r in window["classes"] if r["requests"]}
    samples = window["samples"] or []
    checks = {}
    seconds = window["duration_ns"] / 1e9
    classes = {"ingest/heartbeat", "dispatch/pull", "dispatch/result"}
    if not window["drain"]:
        classes |= {"ingest/telemetry", "ingest/metrics", "dispatch/create", "query/instances",
                    "query/overview", "asset/inventory", "asset/packages"}
    if window["terminals"]:
        classes.add("terminal/idle")
    checks["coverage"] = (classes == rows.keys() and window["wall_ns"] >= window["duration_ns"]
                          and len(window["classes"]) == len({r["class"] for r in window["classes"]}))
    if window["name"] == "steady":
        required = {"ingest/heartbeat": 30000, "ingest/metrics": 120000, "ingest/telemetry": 60000,
                    "dispatch/create": 900, "dispatch/pull": 30000}
        checks["offered_load"] = all(rows.get(k, {}).get("requests") == n for k, n in required.items())
    checks["success_latency"] = all(r["requests"] > r["errors"] and 0 < r["p99_ns"] < 500_000_000
                                    for r in rows.values()) and bool(rows)
    checks["http"] = all(not (r["errors"] or r["timeouts"] or r["http_429"]) for r in rows.values())
    fresh = window["freshness"]
    checks["heartbeat"] = fresh["agents"] == agents and fresh["last_seen_over_180s"] == 0
    checks["curve"] = sum(t["requests"] for t in window["curve"]) == sum(r["requests"] for r in rows.values())
    stamps = [datetime.fromisoformat(t["at"].replace("Z", "+00:00")) for t in samples]
    checks["sampled"] = (window["scrape_errors"] == 0 and len(samples) >= int(seconds // 5) + 1
                         and all(t["process_resident_memory_bytes"] > 0 for t in samples)
                         and all(0 < (b - a).total_seconds() < 10 for a, b in zip(stamps, stamps[1:])))
    checks["audit"] = bool(samples) and samples[-1]["audit_queue_depth"] == 0 and all(
        t["audit_dropped_total"] == 0 for t in samples)
    delta = {k: samples[-1][k] - samples[0][k] if samples else None
             for k in ("bpf_accepted", "bpf_duplicate", "bpf_stale", "bpf_telemetry_items_total")}
    checks["ingest"] = (delta["bpf_accepted"] == delta["bpf_telemetry_items_total"]
                        == rows.get("ingest/telemetry", {}).get("requests", 0)
                        and delta["bpf_duplicate"] == delta["bpf_stale"] == 0)
    worst = max(rows.values(), key=lambda r: r["p99_ns"], default=None)
    return dict(checks=checks, requests=sum(r["requests"] for r in rows.values()),
                success_qps=round(sum(r["success_qps"] for r in rows.values()), 3),
                worst=worst["class"] if worst else None, p99_ms=round(worst["p99_ns"]/1e6, 3) if worst else None,
                rss_mib=round(max((t["process_resident_memory_bytes"] for t in samples), default=0)/2**20, 2),
                audit_peak=max((t["audit_queue_depth"] for t in samples), default=None),
                audit_drops=samples[-1]["audit_dropped_total"] if samples else None,
                samples=len(samples), delta=delta, age_p99_s=fresh["p99_age_ns"]/1e9,
                age_max_s=fresh["max_age_ns"]/1e9)


def summary(root):
    report = json.loads(read(root, "report.json"))
    params = json.loads(read(root, "inputs.json"))
    setup = report["setup"]
    ledger = report["tasks"]
    inputs = report["params"]

    def tsv(name):
        return csv.reader(read(root, name + ".tsv").splitlines(), delimiter="\t")

    tasks = reconcile(ledger, tsv("tasks"), tsv("audit"), inputs["task_targets"])
    phases = {w["name"]: phase(w, setup["agents"]) for w in report["windows"]}
    durations = [w["duration_ns"]/1e9 for w in report["windows"]]
    issued = Counter(r["phase"] for r in ledger["created"])
    totals = Counter()
    for w in report["windows"]:
        for r in w["classes"]:
            totals[r["class"]] += r["requests"]
    redis = dict(t.split(":", 1) for t in read(root, "redis.txt").splitlines() if ":" in t)
    checks = dict(
        fixed_build=(params["app"] == APP_SHA and params["config"] == CONFIG_SHA
                     and params["images"] == IMAGES and params["db"] in ("mysql", "postgres")
                     and ("PostgreSQL" if params["db"] == "postgres" else "8.0.") in read(root, "version.tsv")),
        full_scale=(not params["smoke"] and setup["agents"] == setup["registered"] == setup["assignments"] == 1000
                    and inputs["heartbeat"] == "1m0s" and inputs["task_targets"] == 10
                    and inputs["task"] == "2s" and inputs["metrics"] == "15s" and inputs["telemetry"] == "30s"
                    and inputs["bucket"] == "10s" and inputs["workers"] == 16 and inputs["console"] == "50ms" and inputs["terminal_idle"] == "2s"),
        sequence=(list(phases) == ["warmup", "steady", "terminal-off", "idle-terminal", "recovery", "burst", "drain"]
                  and durations == [120, 1800, 120, 120, 120, 60, 120]),
        ledger=tasks["ok"] and tasks["tasks"] == totals["dispatch/create"]
        and tasks["receipts"] == totals["dispatch/result"]
        and issued == Counter({"warmup": 60, "steady": 900, "idle-terminal": 60, "terminal-off": 60, "burst": 30}),
        redis=redis.get("rejected_connections") == redis.get("evicted_keys") == "0",
        steady=all(phases.get("steady", {}).get("checks", {"missing": False}).values()))
    return dict(db=params["db"], checks=checks, phases=phases, ledger=tasks,
                total_requests=sum(totals.values()), measured_steady_ok=all(checks.values()))


if __name__ == "__main__":
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("root", type=Path)
    args = ap.parse_args()
    result = summary(args.root)
    print(json.dumps(result, indent=2))
    sys.exit(0 if result["measured_steady_ok"] else 1)
