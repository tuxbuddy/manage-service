"""C01 optional internal notification chain. Never write the temporary bearer secret to results."""
import hashlib
import json
import os
from pathlib import Path
import time
from urllib.parse import urlencode

PROM = "prom/prometheus@sha256:edf14390f821ce04e6544c7e32624348af1e366f896774009b22ca626f8fc6e7"
ALERT = "prom/alertmanager@sha256:1b56f9349f3db93144b869575f1d682e206918166a596f601cca350dbf45bb58"
CONFIGS = Path(__file__).parent.resolve() / "observe"


def inputs():
    return {"images": [PROM, ALERT], "routing": "round-robin-among-live",
            "configs": {name: hashlib.sha256((CONFIGS / name).read_bytes()).hexdigest()
                        for name in ("prometheus.yml", "rules.yml", "alertmanager.yml")}}


def configure(services, private):
    # Config files from a 077 checkout and the one-run credential must be
    # readable only by our runner's uid. The database directories are ephemeral.
    bearer = private / "metrics"
    bearer.write_text(services["r1"]["environment"]["METRICS_TOKEN"])
    bearer.chmod(0o600)
    services["edge"]["environment"]["C01_OBSERVED"] = "yes"

    def sidecar(name, image, memory, args, volumes):
        store = private / name
        store.mkdir(mode=0o700)
        return dict(image=image, platform="linux/arm64", pull_policy="never", cpus=0.5,
                    user=f"{os.getuid()}:{os.getgid()}", mem_limit=memory,
                    command=args, environment={"GOMAXPROCS": "1"},
                    volumes=[f"{store}:/{name}", *volumes],
                    cap_drop=["ALL"], security_opt=["no-new-privileges"])

    services["notifications"] = sidecar("alertmanager", ALERT, "128m",
        ["--config.file=/lab-alerts.yml", "--storage.path=/alertmanager", "--cluster.listen-address="],
        [f"{CONFIGS}/alertmanager.yml:/lab-alerts.yml:ro"])
    services["observer"] = sidecar("prometheus", PROM, "512m",
        ["--config.file=/lab-prom.yml", "--storage.tsdb.path=/prometheus"],
        [f"{CONFIGS}/prometheus.yml:/lab-prom.yml:ro", f"{CONFIGS}/rules.yml:/lab-rules.yml:ro",
         f"{bearer}:/lab-metrics:ro"])


def start(lab):
    lab.run("up", "-d", "--no-deps", "notifications", "observer")
    # Require both synthetic positive controls through the real rule, router
    # and webhook before starting the workload. No live queue is manipulated.
    path = lab.out / "notifications.tsv"
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        data = path.read_text() if path.exists() else ""
        if all(f"\tcontrol\tedge:18081\t{name}\tfiring\t" in data for name in ("AuditBacklog", "AuditDrop")):
            print("both audit positive controls received", flush=True)
            return
        time.sleep(1)
    raise RuntimeError("missing notification controls")


def capture(lab):
    def api(path, **query):
        url = "http://observer:9090/api/v1/" + path + "?" + urlencode(query)
        raw = lab.run("exec", "-T", "edge", "wget", "-qO-", url, capture=True)
        response = json.loads(raw)
        if response["status"] != "success" or response.get("warnings"):
            raise ValueError("incomplete observer response")
        return response["data"]

    # One instant range vector preserves original scrape times. A range query
    # at a fixed evaluation step could fill a dropout with the previous value.
    series = api("query", query='{__name__=~"up|app_audit_queue_.*|ALERTS|prometheus_.*_total"}[80m]')
    if series["resultType"] != "matrix":
        raise ValueError("expected raw sample matrix")
    allowed = {"__name__", "instance", "job", "alertname", "alertstate", "rule_group", "alertmanager"}
    rows = []
    for row in series["result"]:
        labels = {k: v for k, v in row["metric"].items() if k in allowed}
        rows.append({"metric": labels, "values": row["values"]})
    rules = api("rules", type="alert")["groups"]
    status = [{"name": rule["name"], "health": rule["health"], "duration": rule["duration"]}
              for group in rules for rule in group["rules"]]
    record = dict(inputs=inputs(), rules=status, series=rows)
    (lab.out / "observer.json").write_text(json.dumps(record, separators=(",", ":")) + "\n")
    print("raw monitoring series", len(rows), "rules", status, flush=True)
