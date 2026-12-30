"""C01 fault controller, limited to containers created by this invocation."""
import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import runpy
import secrets
import subprocess as sp
import tempfile
import time

import monitor
from prepare import PIN

MEMBERS = ("r1", "r2", "r3")
LEASE = """SELECT name,holder,fencing_token,expires_at,updated_at FROM leader_leases
           WHERE name IN ('repo-scheduler','alert-evaluator','node-task-reaper') ORDER BY name"""
IN_FLIGHT = """SELECT task_id,attempt_id,agent_id,id,status FROM ops_task_targets
               WHERE status IN ('pending','sent','running','unknown') ORDER BY task_id,id"""
BASE_LAB = "21ff973ea13925fa158491f2b8b96b52593c8ca1d79e5ff5546255fe5fb1ea07"


def dump(path, obj):
    path.write_text(json.dumps(obj, indent=2) + "\n")


def stamp():
    return time.time_ns() // 1000


def save_inputs(out, driver, smoke, tmp, base, private):
    digest = base["digest"]
    if digest(tmp / "service") != base["APP_SHA"] or digest(tmp / "config.yaml") != base["CONFIG_SHA"]:
        raise ValueError("candidate mismatch")
    manifest = base["spec"](driver, out, tmp / "service", tmp / "load", tmp / "config.yaml", smoke)
    services = manifest["services"]
    ref = services.pop("service")
    for name in MEMBERS:
        node = services[name] = copy.deepcopy(ref)
        node["hostname"] = name
        node["environment"]["COORDINATION_ENABLED"] = "true"
    services["edge"] = base["service"]("base", 2, "512m", {},
        "wget -q -O /dev/null http://127.0.0.1:18080/ready", entrypoint=["/edge"],
        volumes=[f"{tmp / 'edge'}:/edge:ro", f"{out}:/out"], user=f"{os.getuid()}:{os.getgid()}",
        cap_drop=["ALL"], security_opt=["no-new-privileges"])
    if os.getenv("C01_OBSERVED") == "yes":
        monitor.configure(services, private)
    if os.getenv("C01_DELIVERY") == "yes":
        if not smoke or os.getenv("C01_OBSERVED") == "yes":
            raise ValueError("use a separate disposal run for delivery controls")
        services["load"]["environment"]["C01_DELIVERY"] = "yes"
    cmd = services["load"]["command"]
    cmd[cmd.index("-base")+1] = "http://edge:18080"
    record = dict(b01=PIN, db=driver, smoke=smoke, app=base["APP_SHA"],
         config=base["CONFIG_SHA"], images=base["IMAGES"], args=cmd, load=digest(tmp / "load"),
         edge=digest(tmp / "edge"), limits={k: [v["cpus"], v["mem_limit"]] for k, v in services.items()})
    if os.getenv("C01_DELIVERY") == "yes":
        record["delivery_control"] = True
    dump(out / "inputs.json", record)
    return manifest


class Lab:
    def __init__(self, driver, out, spec):
        self.driver, self.out = driver, out
        self.cmd = ["docker", "compose", "-p", "c01-" + secrets.token_hex(8), "-f", str(spec)]

    def run(self, *args, capture=False, timeout=90):
        return sp.run(self.cmd + list(args), check=True, text=True, timeout=timeout,
                      stdout=sp.PIPE if capture else None).stdout

    def query(self, query):
        statement = ('MYSQL_PWD="$MYSQL_PASSWORD" mysql -N -B -u bench bench -e "$1"'
                     if self.driver == "mysql" else
                     'psql -U bench -d bench -qAt -F "$(printf \'\\t\')" -v ON_ERROR_STOP=1 -c "$1"')
        return self.run("exec", "-T", "db", "sh", "-ec", statement, "read", query, capture=True)

    def snapshot(self):
        before = stamp()
        records = [row.split("\t") for row in self.query(LEASE).splitlines()]
        after = stamp()
        with (self.out / "leases.tsv").open("a") as f:
            for row in records:
                print(before, after, *row, file=f, sep="\t")
        return {row[0]: row[1:] for row in records}

    def interrupt(self, process, smoke):
        out = self.out

        def wait_for(path, seconds):
            end = time.monotonic() + seconds
            while not (out / path).is_file():
                if process.poll() is not None or time.monotonic() > end:
                    raise RuntimeError("driver did not reach " + path)
                time.sleep(.025)

        delivery = os.getenv("C01_DELIVERY") == "yes"
        if delivery:
            wait_for("ready-loss", 180)
        else:
            # The driver publishes a complete report after each window, starting with warmup.
            wait_for("report.json", 900)
            if json.loads((out / "report.json").read_text())["windows"][-1]["name"] != "warmup":
                raise RuntimeError("missed first checkpoint")
            print("steady window, three live processes", flush=True)
            time.sleep(1 if smoke else 180)
            self.snapshot()
            (out / "armed").touch(exist_ok=False)
            wait_for("held", 9 if smoke else 35)
        leases = self.snapshot()
        holder, token, *_ = leases["repo-scheduler"]
        member = holder.split("-")[0]
        if member not in MEMBERS:
            raise ValueError("unrecognized lease owner")
        target = self.run("ps", "-q", member, capture=True).strip()
        if len(target) != 64 or not all(c in "0123456789abcdef" for c in target):
            raise ValueError("expected exactly one running container")
        pending = self.query(IN_FLIGHT)
        (out / "inflight.tsv").write_text(pending)
        at = stamp()
        self.run("kill", "--signal", "SIGKILL", member, timeout=12)
        done = stamp()
        code = sp.check_output(["docker", "inspect", "--format", "{{.State.ExitCode}}", target], text=True).strip()
        (out / "resume").touch(exist_ok=False)
        cutoff = dict(start_us=at, stopped_us=done, confirmed_us=stamp(), exit_code=int(code),
                      name=member, holder=holder, token=int(token))
        dump(out / "cut.json", cutoff)
        if code != "137":
            raise RuntimeError("uncertain stop")
        print("stopped", member, "token", token, "in-flight snapshot", len(pending.splitlines()), flush=True)
        finish = time.monotonic() + (10 if smoke and not delivery else 290)
        while time.monotonic() < finish and process.poll() is None:
            self.snapshot()
            time.sleep(1)

    def trial(self, smoke, base):
        try:
            # First boot runs migrations before any other server opens this database.
            for name in (*MEMBERS, "edge"):
                self.run("up", "-d", "--wait", "--wait-timeout", "300", name, timeout=380)
            leases = self.snapshot()
            if os.getenv("C01_DELIVERY") == "yes":
                end = time.monotonic() + 90
                while "repo-scheduler" not in leases or "node-task-reaper" not in leases:
                    if time.monotonic() > end:
                        raise RuntimeError("no active leases before control")
                    time.sleep(1)
                    leases = self.snapshot()
            observing = os.getenv("C01_OBSERVED") == "yes"
            if observing:
                monitor.start(self)
            process = sp.Popen(self.cmd + ["run", "--rm", "--no-deps", "-T", "load"])
            try:
                self.interrupt(process, smoke)
                if process.wait(timeout=3300):
                    raise RuntimeError("load failed")
            finally:
                if process.poll() is None:
                    process.terminate()
                    process.wait(timeout=20)
            self.snapshot()
            time.sleep(3)
            if observing:
                monitor.capture(self)
            sql = dict(base["QUERIES"])
            if os.getenv("C01_DELIVERY") == "yes":
                sql["requests"] = ("SELECT id,attempt_id,action,payload_json FROM ops_tasks "
                                   "WHERE action='config_fetch' ORDER BY id")
            sql["audit"] = sql["audit"].replace("LIKE 'perf1000-%'", "LIKE 'perf1000-%' OR request_id LIKE 'c01-%'")
            for label, q in sql.items():
                (self.out / (label + ".tsv")).write_text(self.query(q))
            info = self.run("exec", "-T", "cache", "redis-cli", "INFO", capture=True)
            (self.out / "redis.txt").write_text("\n".join(s for s in info.splitlines()
                if s.startswith(("redis_version:", "total_commands_processed:", "evicted_keys:", "rejected_connections:"))) + "\n")
        except Exception:
            for name in (*MEMBERS, "edge", "observer", "notifications"):
                try:
                    lines = self.run("logs", "--no-log-prefix", "--tail", "40", name, capture=True)
                    hints = ["permission denied", "no such file", "connection refused", "access denied",
                             "timeout", "invalid configuration", "migration failed", "no such host", "too many connections", "parsing", "loading config", "unknown", "level=error"]
                    print(name, [s for s in hints if s in lines.lower()], flush=True)
                except sp.SubprocessError:
                    pass
            raise
        finally:
            self.run("down", "--volumes", "--remove-orphans", "--timeout", "10", timeout=180)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("db", choices=("mysql", "postgres"))
    ap.add_argument("b01", type=Path)
    ap.add_argument("tmp", type=Path)
    ap.add_argument("out", type=Path)
    ap.add_argument("--smoke", action="store_true")
    a = ap.parse_args()
    os.umask(0o077)
    if os.getenv("C01_DISPOSABLE") != "yes":
        raise ValueError("use only an isolated disposable runner")
    path = a.b01 / "scripts/e2e/capacity.py"
    if hashlib.sha256(path.read_bytes()).hexdigest() != BASE_LAB:
        raise ValueError("unexpected B01 lab")
    base = runpy.run_path(str(path))
    out = a.out.resolve()
    out.mkdir(exist_ok=False)
    with tempfile.TemporaryDirectory() as d:
        spec = Path(d) / "compose.json"
        dump(spec, save_inputs(out, a.db, a.smoke, a.tmp.resolve(), base, Path(d)))
        Lab(a.db, out, spec).trial(a.smoke, base)


if __name__ == "__main__":
    main()
