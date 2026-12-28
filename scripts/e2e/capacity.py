#!/usr/bin/env python3
"""Isolated Linux/arm64 perf1000 lab. Never accepts a target URL or user credentials."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile

APP_SHA = "2136bd0f5760d6e714a3832e940eff9075fc9f8621ac64d2f0d70d83a94f0018"
CONFIG_SHA = "03bb0d210641de3d0fbdaf9104c2172717f887055024e764d161f6f4617e6802"
IMAGES = {
    "base": "alpine@sha256:b5ac4df5e99669dffdfe70f57cf3002dc86c84de66424814811c8c035428ed4a",
    "postgres": "postgres@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93",
    "mysql": "mysql@sha256:7dcddc01f13bab2f15cde676d44d01f61fc9f99fe7785e86196dfc07d358ae2b",
    "redis": "redis@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe",
}
QUERIES = {
    "tasks": """SELECT t.id,t.attempt_id,t.status,x.id,x.agent_id,x.attempt_id,x.status,
               CASE WHEN x.leased_at IS NOT NULL THEN 1 ELSE 0 END,
               CASE WHEN x.finished_at IS NOT NULL THEN 1 ELSE 0 END
               FROM ops_tasks t LEFT JOIN ops_task_targets x ON x.task_id=t.id
               ORDER BY t.id,x.id""",
    "audit": """SELECT id,request_id,status,semantic_action,actor_type
                FROM audit_logs WHERE request_id LIKE 'perf1000-%' ORDER BY id""",
    "version": "SELECT version()",
}


def digest(p):
    return hashlib.sha256(p.read_bytes()).hexdigest()


def service(image, cpus, memory, env, check=None, **kwargs):
    v = dict(image=IMAGES[image], cpus=cpus, mem_limit=memory, environment=env,
             pull_policy="never", platform="linux/arm64", **kwargs)
    if check:
        v["healthcheck"] = dict(test=["CMD-SHELL", check], interval="3s", timeout="5s", retries=240)
    return v


def spec(db, out, app, load, config, smoke):
    key = secrets.token_hex(32)
    admin = "Te!9" + secrets.token_hex(12)
    metrics = secrets.token_hex(32)
    if db == "mysql":
        database = service(db, 2, "1280m", dict(MYSQL_USER="bench", MYSQL_DATABASE="bench",
                           MYSQL_PASSWORD=key, MYSQL_ROOT_PASSWORD=secrets.token_hex(32)),
                           'MYSQL_PWD="$$MYSQL_PASSWORD" mysql -h 127.0.0.1 -u bench bench -e "SELECT 1"')
    else:
        database = service(db, 2, "1280m", dict(POSTGRES_USER="bench", POSTGRES_DB="bench",
                           POSTGRES_PASSWORD=key), "pg_isready -h 127.0.0.1 -U bench -d bench")
    redis = service("redis", 1, "256m", {}, "redis-cli ping | grep -q PONG")
    env = dict(CONFIG_PATH="/etc/manage/config.yaml", SERVER_MODE="release", SERVER_HOST="0.0.0.0",
               SERVER_PORT="18080", MIGRATION_MODE="auto", DB_DRIVER=db, DB_HOST="db",
               DB_PORT="3306" if db == "mysql" else "5432", DB_USER="bench", DB_NAME="bench",
               DB_PASSWORD=key, DB_SSL_MODE="disable", REDIS_ADDR="cache:6379", LOG_LEVEL="warn",
               ARTIFACT_ROOT="/data/artifacts", REPOSITORY_PUBLISH_ROOT="/data/publish",
               AI_ATTACHMENT_DIR="/data/ai-attachments", AI_SERVICE_BASE_URL="",
               AUTH_JWT_SECRET=secrets.token_hex(36), AGENT_ONETIME_TOKEN_ONLY="true",
               ADMIN_INITIAL_PASSWORD=admin, METRICS_TOKEN=metrics, GOMAXPROCS="2")
    svc = service("base", 2, "1280m", env, "wget -q -O /dev/null http://127.0.0.1:18080/health",
                  entrypoint=["/app"], volumes=[f"{app}:/app:ro", f"{config}:/etc/manage/config.yaml:ro"],
                  depends_on={n: {"condition": "service_healthy"} for n in ("db", "cache")},
                  cap_drop=["ALL"], security_opt=["no-new-privileges"])
    args = ["-capacity", "-base", "http://service:18080", "-json-out", "/out/report.json",
            "-agents", "12" if smoke else "1000", "-setup-workers", "4" if smoke else "12",
            "-duration", "12s" if smoke else "30m", "-heartbeat-every", "4s" if smoke else "60s",
            "-metrics-every", "2s" if smoke else "15s", "-telemetry-every", "4s" if smoke else "30s",
            "-console-workers", "1" if smoke else "16", "-console-every", "50ms",
            "-task-every", "2s", "-bucket", "2s" if smoke else "10s"]
    driver = service("base", 2, "768m", dict(METRICS_TOKEN=metrics, LOADTEST_PASSWORD=admin, GOMAXPROCS="2"),
                     entrypoint=["/load"], user=f"{os.getuid()}:{os.getgid()}", command=args, cap_drop=["ALL"], security_opt=["no-new-privileges"],
                     volumes=[f"{load}:/load:ro", f"{out}:/out"])
    return dict(services=dict(db=database, cache=redis, service=svc, load=driver),
                networks=dict(default=dict(internal=True)))


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--driver", choices=["mysql", "postgres"], required=True)
    for k in ("app", "load", "config", "out"):
        ap.add_argument("--" + k, type=Path, required=True)
    ap.add_argument("--smoke", action="store_true")
    args = ap.parse_args()
    os.umask(0o077)
    out, app, load, config = [p.resolve() for p in (args.out, args.app, args.load, args.config)]
    if digest(app) != APP_SHA or digest(config) != CONFIG_SHA:
        raise SystemExit("candidate digest mismatch")
    out.mkdir(parents=True, exist_ok=False)
    case = spec(args.driver, out, app, load, config, args.smoke)
    meta = dict(db=args.driver, smoke=args.smoke, app=APP_SHA, config=CONFIG_SHA, load=digest(load),
                images=IMAGES, args=case["services"]["load"]["command"])
    (out / "inputs.json").write_text(json.dumps(meta, indent=2) + "\n")
    with tempfile.TemporaryDirectory() as td:
        manifest = Path(td) / "compose.json"
        manifest.write_text(json.dumps(case))
        name = "perf1000-" + secrets.token_hex(8)
        cmd = ["docker", "compose", "-p", name, "-f", str(manifest)]

        def run(*a, capture=False, timeout=600):
            return subprocess.run(cmd + list(a), check=True, timeout=timeout, text=True,
                                  stdout=subprocess.PIPE if capture else None).stdout

        print(name, args.driver, flush=True)
        try:
            try:
                run("up", "-d", "--wait", "--wait-timeout", "900", "service", timeout=1500)
            except subprocess.CalledProcessError:
                lines = run("logs", "--no-log-prefix", "--tail", "30", "service", capture=True)
                # Never forward raw logs, config, SQL queries or environment values.
                hints = ["permission denied", "no such file", "connection refused", "access denied",
                         "timeout", "invalid configuration", "migration failed", "no such host"]
                print("Startup diagnostics:", [h for h in hints if h in lines.lower()], flush=True)
                raise
            run("run", "--rm", "--no-deps", "-T", "load", timeout=4200)
            for tag, q in QUERIES.items():
                sql = ('MYSQL_PWD="$MYSQL_PASSWORD" mysql -N -B -u bench bench -e "$1"'
                       if args.driver == "mysql" else
                       'psql -U bench -d bench -qAt -F "$(printf \'\\t\')" -v ON_ERROR_STOP=1 -c "$1"')
                data = run("exec", "-T", "db", "sh", "-ec", sql, "read", q, capture=True)
                (out / (tag + ".tsv")).write_text(data)
            v = run("exec", "-T", "cache", "redis-cli", "INFO", "all", capture=True)
            (out / "redis.txt").write_text("\n".join(line for line in v.splitlines()
                    if line.startswith(("redis_version:", "total_commands_processed:", "evicted_keys:", "rejected_connections:", "cmdstat_"))) + "\n")
        finally:
            run("down", "--volumes", "--timeout", "15")


if __name__ == "__main__":
    main()
