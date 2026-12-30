"""Local decisions for RFC-0004 review. No network, token or service entry point."""
import re
from dataclasses import dataclass

SITE = ("source", "registration", "anchor", "namespace")
OBJECT = ("root_uid", "replica_set_uid", "pod_uid", "container")
TIME = ("from_ns", "at_ns", "until_ns")
PRIVATE = {"display": "unavailable"}


@dataclass(frozen=True)
class Rights:
    # Independent local test observations. None may come from a browser selector.
    enabled: bool = True
    session: str = "manage-session-1"
    organization: str = "org-1"
    mapped_subject: str = "person-1"
    audience: str = "manage-lab"
    service: str = "dedicated-reader"
    purpose: str = "workload-evidence"
    source_still_authorized: bool = True
    historical_read: bool = True
    audit_available: bool = True
    contract_supported: bool = True
    projects: frozenset = frozenset(("project-a", "project-b"))
    hosts: frozenset = frozenset()
    age_s: int = 1
    valid_s: int = 60


def admitted(rights, project, host):
    return (rights.enabled is True and rights.session == "manage-session-1"
            and rights.organization == "org-1" and rights.mapped_subject == "person-1"
            and rights.audience == "manage-lab" and rights.service == "dedicated-reader"
            and rights.purpose == "workload-evidence"
            and rights.source_still_authorized is True and rights.historical_read is True
            and rights.audit_available is True and rights.contract_supported is True
            and 0 <= rights.age_s < min(rights.valid_s, 60)
            and project in rights.projects and host in rights.hosts)


def covers(row, instant):
    return row["from_ns"] <= instant < row["until_ns"]


def same(left, right, fields):
    return all(left[k] == right[k] for k in fields)


def decide(selector, records, original, current, *, uncertainty_ns=0):
    """Return (safe presentation, private decision). Match the event, never arrival."""
    def stop(reason):
        return dict(PRIVATE), reason

    if not selector:
        return stop("no-selection")
    q = selector
    if (set(q) != set(SITE + OBJECT + ("revision",) + TIME)
            or any(type(q[k]) is not str or not q[k].strip() for k in SITE + OBJECT + ("revision",))
            or any(type(q[k]) is not int for k in TIME)
            or not covers(q, q["at_ns"]) or type(uncertainty_ns) is not int or uncertainty_ns < 0):
        return stop("incomplete")
    at = q["at_ns"]
    lo, hi = at - uncertainty_ns, at + uncertainty_ns

    def overlaps(row):
        return row["from_ns"] <= hi and lo < row["until_ns"]

    # Check uniqueness BEFORE filtering by the requested revision or the caller's scope.
    bindings = [b for b in records["bindings"] if same(b, q, SITE) and overlaps(b)]
    if len(bindings) != 1:
        return stop("binding-count")
    b = bindings[0]
    if b["revision"] != q["revision"] or b["active"] is not True or b["target"] != "manage-lab":
        return stop("binding-invalid")
    placed = [p for p in records["placements"] if same(p, q, SITE + OBJECT) and overlaps(p)]
    if len(placed) != 1:
        return stop("placement-count")
    p = placed[0]
    if (not all(covers(r, lo) and covers(r, hi) for r in (b, p, q))
            or not all(r["from_ns"] <= q["from_ns"] and q["until_ns"] <= r["until_ns"] for r in (b, p))):
        return stop("split-window")
    if not p["node_uid"] or not p["host"] or b["nodes"].get(p["node_uid"]) != p["host"]:
        return stop("node-reassigned")
    project, host = b["project"], p["host"]
    if records["current_projects"].get(host) != project:
        return stop("moved")
    if not admitted(original, project, host) or not admitted(current, project, host):
        return stop("access")
    if not p["runtime"] or not re.fullmatch("[0-9a-f]{64}", p["container_id"] or ""):
        return stop("instance-incomplete")
    samples = [s for s in records["samples"] if s["at_ns"] == at and same(
        s, p, ("node_uid", "host", "runtime", "container_id", "pod_uid", "container", "namespace"))]
    if len(samples) != 1 or samples[0]["complete"] is not True:
        return stop("sample-count-or-quality")
    sample = samples[0]
    return {
        "display": "matched", "evidence": sample["id"], "host": host,
        "container_id": p["container_id"], "at_ns": at,
        "delta_throttled": sample["delta_throttled"]
    }, "matched"
