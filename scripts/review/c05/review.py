"""Executable RFC-0006 examples. One synthetic case per ledger; no I/O beyond fixtures."""
from copy import deepcopy
from dataclasses import dataclass
from datetime import datetime, timedelta
import hashlib
import json
from pathlib import Path
from threading import RLock

FIX = Path(__file__).resolve().parent / "fixture"
CASE = "alert:1"
CONFIG = "offline-example/v1"
BINDING = {"case_ref": CASE, "diagnosis": "D", "attempt": 2, "snapshot": "S2",
           "project": "P", "generation": "A1"}
INDEX = {"ev_001": "E71", "ev_002": "E75", "ev_003": "E89"}


def fixture(name):
    return json.loads((FIX / (name + ".json")).read_bytes())


def digest(obj):
    return hashlib.sha256(json.dumps(obj, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


@dataclass(frozen=True)
class Access:
    subject: str = "u1"
    session: str = "local-1"
    organization: str = "org1"
    department: str = "ops"
    project: str = "P"
    generation: str = "A1"
    member: bool = True
    historical_read: bool = True
    host_read: bool = True
    mapped: bool = True
    ai: bool = True


def require(access, *, host=False, advice=True):
    if (access.subject != "u1" or access.session != "local-1" or access.department != "ops"
            or access.organization != "org1" or access.project != "P" or access.generation != "A1"
            or access.member is not True or access.mapped is not True or access.historical_read is not True
            or (host and access.host_read is not True) or (advice and access.ai is not True)):
        raise PermissionError("unavailable")


def usable(record, window):
    t = datetime.fromisoformat
    return (record["quality"] == "valid" and "value" in record
            and t(window["start"]) <= t(record["observed_at"]) < t(window["end"]))


def preview(access, chosen, source):
    require(access)
    if not chosen or len(set(chosen)) != len(chosen) or not set(chosen) <= INDEX.keys():
        raise ValueError("select distinct evidence")
    base = fixture("input")
    rows = []
    for expected in base["records"]:
        ref = expected["evidence_id"]
        if ref not in chosen:
            continue
        require(access, host=ref == "ev_003")
        match = [r for r in source["records"] if r["evidence_id"] == ref]
        if len(match) != 1 or not usable(match[0], base["observed_window"]):
            raise ValueError("missing or expired")
        if any(match[0].get(k) != v for k, v in expected.items()):
            raise ValueError("changed record; new review required")
        # This fixture permits only the independently reviewed fields, never extra labels or raw text.
        rows.append(expected)
    if any(source.get(k) != base[k] for k in ("target", "attempt_ref", "observed_window")):
        raise ValueError("different attempt, object or window")
    return dict(base, records=rows)


def check_answer(snapshot, reply):
    # A closed, human-reviewed example, not a general semantic judge or execution interface.
    if reply != fixture("advice"):
        raise ValueError("unknown wording, status, relation or action")
    ids = [r["evidence_id"] for r in snapshot["records"]]
    for claim in reply["claims"]:
        for ref in claim["supporting_ids"] + claim["opposing_ids"]:
            if ids.count(ref) != 1:
                raise ValueError("citation outside the confirmed snapshot")
    return {ref: INDEX[ref] for ref in ids}


class Trial:
    """Test adapter only. Sending increments a counter; it cannot call a model."""
    def __init__(self):
        self.source = fixture("input")
        self.jobs = {}
        self.sends = 0
        self.lock = RLock()
        self.enabled = True

    def show(self, access, chosen):
        if not self.enabled:
            raise PermissionError("unavailable")
        return preview(access, chosen, self.source)

    def confirm(self, access, key, shown, *, consent=False, config=CONFIG):
        with self.lock:
            require(access)
            if consent is not True or not key:
                raise ValueError("explicit confirmation required")
            chosen = tuple(row["evidence_id"] for row in shown["records"])
            snapshot = self.show(access, chosen)
            if snapshot != shown:
                raise ValueError("preview changed")
            stamp = digest([BINDING, snapshot, config])
            if key in self.jobs:
                job = self.jobs[key]
                if job["digest"] != stamp:
                    raise ValueError("idempotency conflict")
                self._authorize(access, key)
                return job["request"]
            if config != CONFIG:
                raise ValueError("unsupported configuration")
            n = len(self.jobs) + 1
            self.jobs[key] = dict(request=f"Q{n}", binding=dict(BINDING), digest=stamp, config=config,
                                  chosen=chosen, snapshot=snapshot, session=f"L{n}", status="queued", feedback=[])
            return self.jobs[key]["request"]

    def _authorize(self, access, key):
        require(access)
        job = self.jobs[key]
        if not self.enabled or job["status"] == "retired":
            raise PermissionError("unavailable")
        fresh = self.show(access, job["chosen"])
        if job["snapshot"] != fresh or digest([BINDING, fresh, job["config"]]) != job["digest"]:
            raise ValueError("snapshot changed")
        return job

    def send(self, access, key):
        with self.lock:
            job = self._authorize(access, key)
            if job["status"] == "queued":
                self.sends += 1
                job["status"] = "pending"
            return job["status"]

    def finish(self, access, key, request, session, stamp, reply):
        with self.lock:
            job = self._authorize(access, key)
            if (job["status"] != "pending" or request != job["request"]
                    or session != job["session"] or stamp != job["digest"]):
                raise ValueError("late or foreign reply")
            if reply is None:
                job["status"] = "unknown"
                return
            refs = check_answer(job["snapshot"], reply)
            job.update(status="unverified", original=deepcopy(reply),
                       advice="V" + request[1:], references=refs)

    def read(self, access, key):
        with self.lock:
            return deepcopy(self._authorize(access, key))

    def manual(self, access, key):
        with self.lock:
            require(access, host="ev_003" in self.jobs[key]["chosen"], advice=False)
            return dict(case_ref=CASE, diagnosis="D", feedback=deepcopy(self.jobs[key]["feedback"]))

    def revoke(self):
        with self.lock:
            for job in self.jobs.values():
                job["status"] = "retired"

    def record(self, access, key, advice, fid, decision, correction=""):
        with self.lock:
            job = self._authorize(access, key)
            if job.get("advice") != advice or job["status"] != "unverified":
                raise ValueError("no such advice")
            if not fid or decision not in ("accept", "reject", "supplement", "pending"):
                raise ValueError("invalid decision")
            history = job["feedback"]
            row = dict(id=fid, advice=advice, by=access.subject, decision=decision, correction=correction)
            for prev in history:
                if prev["id"] == fid:
                    if any(prev[k] != v for k, v in row.items()):
                        raise ValueError("feedback conflict")
                    return
            row["previous"] = history[-1]["id"] if history else None
            row["at"] = (datetime.fromisoformat("2026-12-20T10:02:00+00:00")
                         + timedelta(seconds=len(history))).isoformat()
            history.append(row)

    def stop(self):
        with self.lock:
            self.enabled = False
            self.revoke()


def retest(access, *, completed="10:03", generation="A1", samples=120, value=16,
           observed="10:14", quality="valid", attempt=1):
    require(access, advice=False)
    start = datetime.fromisoformat("2026-12-20T10:05:00Z")
    end = start + timedelta(minutes=10)
    clock = lambda hm: datetime.fromisoformat(f"2026-12-20T{hm}:00Z")
    result = dict(case_ref=CASE, diagnosis="D", diagnosis_attempt=2, task="T", attempt=attempt,
                  action_completed_at=clock(completed).isoformat() if completed else None,
                  window=[start.isoformat(), end.isoformat()], samples=samples, verdict="inconclusive")
    for missing, reason in (
        (not completed or clock(completed) > start, "action not complete before window"),
        (generation != "A1", "object changed"),
        (not start <= clock(observed) < end, "outside post-window"),
        (quality != "valid" or not samples or samples < 0 or value is None, "missing observations"),
    ):
        if missing:
            return dict(result, reason=reason)
    before = fixture("input")["records"][0]["value"]
    diff = round((before - value) / before * 100, 2)
    return dict(result, before_ms=before, after_ms=value, change_percent=diff,
                verdict="improved" if diff >= 30 else "not-improved", over_limit=value > 10)
