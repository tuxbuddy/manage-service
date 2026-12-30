"""Build a test-only copy of B01's simulator with the three instrumentation hooks."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys

PIN = "6ad229212d2270e9b99f62558748c9a9c1132b70"
HERE = Path(__file__).resolve().parent
FILES = {
    "main.go": "f52c0add6d665e8b0e53bacc7c9147def86781b25f076833a6ae07b40c14ea18",
    "tasks.go": "d7b0e1f0594b06cf067fb72ad48c83bfa2c1a869b56b99dc368816fed66b9398",
    "capacity.go": "7a8f97320df7eb1b0c5f13d798dfc61e2152ed6d60426f4b58e45ea3209cd0f0",
    "capacity_test.go": "9902cd201f917e03ba85415ff11455be3ebb57198f4a617a5c36a64f50a574b7",
}


def before(p, anchor, line):
    src = p.read_text()
    if src.count(anchor) != 1:
        raise ValueError("ambiguous instrumentation point")
    p.write_text(src.replace(anchor, line + "\n" + anchor))


def prepare(source, dest):
    head = subprocess.check_output(["git", "-C", source, "rev-parse", "HEAD"], text=True).strip()
    if head != PIN or subprocess.check_output(["git", "-C", source, "status", "--porcelain", "--untracked-files=no"]):
        raise ValueError("B01 must be clean at " + PIN)
    dest.mkdir()
    for f in ["go.mod", "go.sum"]:
        shutil.copyfile(source / f, dest / f)
    for f, sha in FILES.items():
        src = source / "cmd/perf1000" / f
        if hashlib.sha256(src.read_bytes()).hexdigest() != sha:
            raise ValueError("driver input mismatch")
        shutil.copyfile(src, dest / f)
    shutil.copyfile(HERE / "driver/probe.go", dest / "probe.go")
    shutil.copyfile(HERE / "driver/probe_test.go", dest / "probe_test.go")
    if os.getenv("C01_DELIVERY") == "yes":
        for f in ("delivery.go", "delivery_test.go"):
            shutil.copyfile(HERE / "driver" / f, dest / f)
        before(dest / "capacity.go", "\tledger := &taskLedger{",
               '\tif os.Getenv("C01_DELIVERY") == "yes" { return runDelivery(a, s, c) }')
        return
    before(dest / "capacity.go", "\tledger := &taskLedger{",
           "\tstopObserving := observe(a)\n\tdefer stopObserving()\n"
           "\tcontrols := beginControls(a, s.nodes[0], c.project, steady < 15*time.Minute)")
    before(dest / "capacity.go", "\treturn nil\n}\n\n// 只发出", "\tcontrols.finish()")
    before(dest / "tasks.go", '\t\t\treturn a.call(authAgent, http.MethodPost, fmt.Sprintf("%sops-tasks/',
           "\t\t\teffect(t.ID, t.Attempt, agent, t.Target, true)")


if __name__ == "__main__":
    prepare(Path(sys.argv[1]), Path(sys.argv[2]))
