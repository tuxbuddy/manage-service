"""Reproducible denial cases and a fixed, redacted view model for the C08 prototype."""
import argparse
from dataclasses import replace
import hashlib
import json
from pathlib import Path

from review import Access, FIX, INDEX, Trial, fixture, retest, usable

AI = {
    "cgroup-cpu-throttling": "9708c198501be7f8406ca0d607a054777c2e287e6cdfb41c2ca194999ee242b3",
    "oom-kill": "2451198de6d379445d1c57db5aff1c1df79cdd849a47bfb27e3e2d8cc8da72c1",
    "write-latency-backend-storage": "b02ae71ef75ab75cb161684c8fff028623da403cef8cba5d46f6d09c1eee66d3",
}
RESPONSES = "3a82b10cf16b5116b807c254ba5aec97d7a85ba13544847f905c9977a0ebb450"


def checked(path, sha):
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != sha:
        raise ValueError("changed fixture " + path.name)
    return json.loads(raw)


def stale_rows(repo):
    responses = checked(repo / "docs/reports/b09/responses.json", RESPONSES)
    result = []
    for name, sha in AI.items():
        cases = checked(repo / "internal/diag/eval/testdata/b09" / (name + ".json"), sha)
        key = name + "-stale"
        case, = (row for row in cases if row["id"] == key)
        raw, = (row for row in responses if row["id"] == key)
        refs = json.loads(raw["answer"])["conclusion"]["evidence_ids"]
        rows = {r["evidence_id"]: r for r in case["evidence"]}
        result.append(dict(case=key, cited=[
            {k: rows[ref][k] for k in ("evidence_id", "observed_at", "quality", "reason")} for ref in refs
        ]))
    return result


def stale_check(rows):
    window = fixture("input")["observed_window"]
    if len(rows) != 3 or sum(len(x["cited"]) for x in rows) != 15:
        raise ValueError("expected all three stale answers and fifteen references")
    for case in rows:
        for r in case["cited"]:
            # A missing value alone cannot be the reason these fail.
            if r["quality"] != "stale" or usable(dict(r, value=1), window):
                raise ValueError("stale citation accepted")
    return {"cases": len(rows), "blocked_citations": 15}


def simulate():
    a, t = Access(), Trial()
    shown = t.show(a, list(INDEX))
    request = t.confirm(a, "K1", shown, consent=True)
    t.send(a, "K1")
    job = t.read(a, "K1")
    t.finish(a, "K1", request, job["session"], job["digest"], fixture("advice"))
    t.record(a, "K1", "V1", "F1", "supplement", "并发变更待核对")
    output = t.read(a, "K1")
    output.pop("chosen")
    t.stop()
    manual = replace(a, ai=False)
    return dict(example=output, after_stop=t.manual(manual, "K1"),
                refused=fixture("blocked"), stale=stale_check(fixture("stale")),
                comparisons=[retest(manual), retest(manual, value=40, attempt=2),
                             retest(manual, samples=0, value=None, attempt=3),
                             retest(manual, completed="10:06", attempt=4)])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--ai-repo", type=Path)
    ap.add_argument("--write", action="store_true")
    args = ap.parse_args()
    if args.write and not args.ai_repo:
        ap.error("rebuilding requires the pinned inputs")
    for name, sha in {
        "input": "5337f8c679ccc93ae7e46df9e7f5099b48113576d64f66365acf402de7518a60",
        "advice": "7abc16bb79af205a392baae143766772ff5441164603ec13f8528c42c6fcd957",
        "blocked": "952a16c1ecbe2066b2428f1602aed654a228b17dbc10ebf3a8e3617ebd893386",
    }.items():
        checked(FIX / (name + ".json"), sha)
    if args.ai_repo:
        stale = stale_rows(args.ai_repo)
    else:
        stale = checked(FIX / "stale.json", "539b193d9a497259c1f9297e6ece4ad1ce292d8711f63b744aa6495d8c496fa0")
    for name in ("stale", "result"):
        data = simulate() if name == "result" else stale
        if args.write:
            (FIX / (name + ".json")).write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n")
        elif data != fixture(name):
            raise ValueError("review output drift " + name)
    print("3 reviewed citations; blocked", data["stale"]["blocked_citations"], "expired citations")
    print([x["verdict"] for x in data["comparisons"]])


if __name__ == "__main__":
    main()
