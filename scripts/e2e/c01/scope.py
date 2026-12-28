"""Distinguish the stopped scheduler's cohort from subsequent burst failures."""
from collections import Counter, defaultdict


def require(ok, message):
    if not ok:
        raise ValueError(message)


def check_dispatch(created, run, issued, windows):
    actual = Counter(item["phase"] for item in created)
    require(0 < actual["burst"] <= issued["burst"] and actual == dict(issued, burst=actual["burst"]),
            "incomplete pre-burst creation schedule")
    require([t["request_id"] for t in created] ==
            [f"{run}-{n:06d}" for n in range(1, len(created)+1)], "creation request sequence changed")
    for window in windows:
        name = window["name"]
        sent = [x for x in created if x["phase"] == name]
        unknown = [x for x in sent if x["task_id"] == 0 or x["attempt_id"] == 0]
        rows = [r for r in window["classes"] if r["class"] == "dispatch/create"]
        require(len(rows) <= 1 and len(sent) == sum(r["requests"] for r in rows)
                and len(unknown) == sum(r["errors"] for r in rows), "unexplained dispatch count")
        require(all(x["task_id"] == x["attempt_id"] == 0 and name == "burst" for x in unknown),
                "ambiguous identity outside burst")
    return issued["burst"] - actual["burst"]


def inspect(created, sql, audits, pending, effects, receipts, special, late, skipped):
    """An absent creation response is not proof that no database write happened.

    The original SQL extract did not include the payload's request id. Surface
    possible matches by target membership only. Never invent a join.
    """
    logged = {request: (int(ident), int(status), action, actor) for ident, request, status, action, actor in audits}
    require(len(logged) == len(audits), "duplicate audit request")
    confirmed = {t["task_id"]: t for t in created if t["task_id"]}
    groups = defaultdict(list)
    states = {}
    for task, attempt, parent, target, agent, ta, state, leased, finished in sql:
        key = tuple(map(int, (task, attempt, agent, target)))
        require(key not in states and attempt == ta, "ambiguous SQL key")
        states[key] = (parent, state, leased, finished)
        if key not in special:
            groups[key[0]].append(key[2])
    orphans = sorted(groups.keys() - confirmed.keys())
    missing = []
    for item in created:
        request = item["request_id"]
        entry = logged.get(request)
        if not item["task_id"]:
            require(entry and entry[1] >= 400 and entry[2:] == ("ops.create", "user"),
                    "unconfirmed creation lacks error audit")
            candidates = [n for n in orphans if sorted(groups[n]) == sorted(item["agents"])]
            missing.append(dict(request=request, audit=entry[0], status=entry[1],
                                possible_sql_ids_by_agents_only=candidates))

    callbacks = defaultdict(list)
    for row in receipts:
        key = tuple(row[field] for field in ("task_id", "attempt_id", "agent_id", "target_id"))
        callbacks[key].append(row["accepted"])
    effect_keys = Counter(k[:3] for k in effects.elements())
    accepted = {}
    for key, (parent, state, leased, finished) in states.items():
        ok = parent == state == "success" and leased == finished == "1"
        accepted[key] = ok and effects[key] == effect_keys[key[:3]] == 1 and callbacks[key] == [True]

    unsettled = []
    for key in sorted(states):
        if key in special or accepted[key]:
            continue
        task = confirmed.get(key[0], {})
        unsettled.append(dict(key=list(key), phase=task.get("phase"), request=task.get("request_id"),
                              task_state=states[key][0], target_state=states[key][1],
                              effects=effects[key], receipts=callbacks.get(key, [])))

    require(all(count == 1 for count in pending.values()), "duplicate in-flight identity")
    unresolved = []
    for key in sorted(pending):
        if key == late:
            # Its receipt and audit transitions were verified by controls() and balance().
            ok = states.get(key) == ("success", "success", "1", "1") and effects[key] == effect_keys[key[:3]] == 1
        else:
            item = confirmed.get(key[0])
            ok = (item and item["phase"] == "steady" and item["attempt_id"] == key[1]
                  and key[2] in item["agents"] and accepted.get(key)
                  and logged.get(item["request_id"], ())[1:] == (200, "ops.create", "user"))
        if not ok:
            unresolved.append(list(key))
    return dict(nominal_burst_slots_skipped=skipped, confirmed_creates=len(confirmed),
                unconfirmed_creates=missing, database_tasks=len(groups), database_only_tasks=orphans,
                unsettled_targets=unsettled, accepted_receipts=sum(r["accepted"] is True for r in receipts),
                switch=dict(targets=len(pending), verified=len(pending)-len(unresolved),
                            unresolved=unresolved, reconciled=not unresolved))
