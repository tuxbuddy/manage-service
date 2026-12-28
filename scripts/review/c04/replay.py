"""Recompute historical joins using the independent B08 node / controller record."""
import argparse
import copy
from dataclasses import replace
import hashlib
import json
from pathlib import Path

from history import PRIVATE, Rights, decide

HERE = Path(__file__).resolve().parent
B08 = "0694c69a83ac4f808800117e246048a320480ad33a374c58fd6eea4db68f5646"
KU = "c2c2e683690bed5b7acfbde2194cfadba3940c071e4d8ab792f8c97204794b52"
NODES = "8ee6ee349e66650e55443c0b785c1844e514e4d31d7bba4442b9ec8242d03a10"


def pinned(path, digest):
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != digest:
        raise ValueError(f"input changed: {path.name}")
    return json.loads(raw)


def extract(path):
    data = pinned(path, B08)
    out = dict(bindings=[], placements=[], samples=[], current_projects={})
    for label, site in data["sites"].items():
        rows = [x for x in data["cases"] if x["site"] == label]
        nodes = {v["node_uid"]: v["host_ref"] for v in site["hosts"].values()}
        project = "project-" + label
        out["current_projects"].update({host: project for host in nodes.values()})
        out["bindings"].append(dict(
            source=data["source"], registration=site["registration"], anchor=site["anchor"],
            namespace="phase-b", revision="fixture-" + label, target="manage-lab", active=True,
            project=project, nodes=nodes, from_ns=min(x["start_ns"] for x in rows),
            until_ns=max(x["end_ns"] for x in rows)))
    for i, row in enumerate(data["cases"], 1):
        site, exp, node = data["sites"][row["site"]], row["expected"], row["node"]
        mapping = site["hosts"][exp["node"]]
        host = dict(node_uid=mapping["node_uid"], host=mapping["host_ref"],
                    runtime=mapping["runtime"].split("://")[0])
        out["placements"].append(dict(
            **host, source=data["source"], registration=exp["registration"], anchor=site["anchor"],
            namespace=exp["namespace"], root_uid=exp["root_uid"], replica_set_uid=exp["replica_set_uid"],
            pod_uid=exp["pod_uid"], container_id=exp["container_id"], container="app",
            from_ns=row["start_ns"], until_ns=row["end_ns"]))
        before = row["before"]
        out["samples"].append(dict(
            **host, id=f"E{i:02d}", at_ns=node["at_ns"], pod_uid=node["pod_uid"],
            namespace=node["namespace"], container=node["container_name"], container_id=node["container_id"],
            complete=(node["container_id"] == before["container_id"] and node["at_ns"] > before["at_ns"]
                      and node["nr_throttled"] >= before["nr_throttled"]),
            delta_throttled=node["nr_throttled"] - before["nr_throttled"]))
    out["late"] = dict(at_ns=data["late"]["old"]["at_ns"], received_ns=data["late"]["received_ns"])
    return out


def challenges(q, inv, rights):
    for key, value in {
        "session": "different", "organization": "other", "mapped_subject": "",
        "audience": "ku", "service": "other", "purpose": "write", "enabled": False,
        "source_still_authorized": False, "historical_read": False, "audit_available": False,
        "contract_supported": False, "projects": frozenset(["project-b"]), "hosts": frozenset(),
        "age_s": 60, "valid_s": 1,
    }.items():
        yield key, decide(q, inv, rights, replace(rights, **{key: value}))
    yield "expanded", decide(q, inv, replace(rights, projects=frozenset()), rights)
    for key in ("source", "registration", "anchor", "revision", "namespace", "root_uid",
                "replica_set_uid", "pod_uid", "container"):
        yield key, decide(dict(q, **{key: "changed"}), inv, rights, rights)
    yield "clock", decide(q, inv, rights, rights, uncertainty_ns=q["until_ns"]-q["at_ns"])
    for label, table, change in [
        ("withdrawn", "bindings", {"active": False}), ("different-site", "bindings", {"target": "x"}),
        ("ambiguous", "bindings", None), ("restart", "placements", None),
        ("short-id", "placements", {"container_id": "1234"}), ("orphan", "placements", {"node_uid": ""}),
        ("unknown-runtime", "samples", {"runtime": ""}), ("conflict", "samples", None),
        ("incomplete", "samples", {"complete": False}),
    ]:
        alt = copy.deepcopy(inv)
        if change is None:
            alt[table] += [dict(r) for r in alt[table]]
        else:
            for item in alt[table]:
                item.update(change)
        yield label, decide(q, alt, rights, rights)
    yield "moved", decide(q, dict(inv, current_projects={}), rights, rights)


def run(ku, inv):
    rights = Rights(hosts=frozenset(inv["current_projects"]))
    matched, denied = [], []
    for row in ku["positive"]:
        q = row["selector"]
        view, reason = decide(q, inv, rights, rights)
        if reason != "matched" or row["audit"][-1]["reason"] != "matched":
            raise ValueError(row["case"])
        matched.append(dict(case=row["case"], trace=row["audit"][-1]["trace"], result=view))
    if len(matched) != 9 or len({r["result"]["evidence"] for r in matched}) != 9:
        raise ValueError("expected nine independent observations")
    for row in ku["denied"]:
        view, reason = decide(row.get("selector"), inv, rights, rights)
        if view != PRIVATE or reason != "no-selection":
            raise ValueError("unexpected source disclosure")
        denied.append(dict(case=row["case"], trace=row["audit"][-1]["trace"], reason=reason, result=view))
    q = next(row["selector"] for row in ku["positive"] if row["case"] == "pulse")
    for label, (view, reason) in challenges(q, inv, rights):
        if view != PRIVATE:
            raise ValueError("unexpected disclosure: " + label)
        denied.append(dict(case="manage-" + label, trace="case-pulse", reason=reason, result=view))
    return dict(ku_sha256=KU, b08_sha256=B08, positive=matched, denied=denied)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--b08", type=Path)
    ap.add_argument("--write", action="store_true")
    args = ap.parse_args()
    if args.write and not args.b08:
        ap.error("rebuilding requires the original B08 input")
    ku = pinned(HERE / "handoffs.json", KU)
    inv = extract(args.b08) if args.b08 else pinned(HERE / "inventory.json", NODES)
    report = run(ku, inv)
    for name, content in (("inventory", inv), ("result", report)):
        dest = HERE / (name + ".json")
        if args.write:
            dest.write_text(json.dumps(content, indent=2) + "\n")
        elif json.loads(dest.read_bytes()) != content:
            raise ValueError("stale " + name)
    print("matched", len(report["positive"]), "denied at source", len(ku["denied"]),
          "denied here", len(report["denied"]) - len(ku["denied"]))


if __name__ == "__main__":
    main()
