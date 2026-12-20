"""Compare two local yzapi binaries using fresh SQLite databases and a zero-delay mock."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import socket
import sqlite3
import statistics
import subprocess
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]


def addr():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return "127.0.0.1:%d" % s.getsockname()[1]


@contextlib.contextmanager
def server(cmd, log, **env):
    with log.open("wb") as output:
        proc = subprocess.Popen(cmd, stdout=output, stderr=subprocess.STDOUT, env={
            **{k: v for k, v in os.environ.items() if not k.startswith("YZAPI_")},
            **env,
        })
        try:
            yield
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=60)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise


def run(binary, data, mock, load, scenarios):
    host = addr()
    base = "http://" + host
    token = ""
    password = "Test-Local-127!"

    def post(path, **body):
        req = urllib.request.Request(base + "/api/" + path, data=json.dumps(body).encode(),
                                     headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as r:
            return json.load(r)

    with server([binary], data / "gw.log", YZAPI_DATA_DIR=str(data), YZAPI_LISTEN=host,
                YZAPI_INITIAL_ADMIN_PASSWORD=password, YZAPI_DEV="1"):
        for _ in range(150):
            try:
                urllib.request.urlopen(base + "/health/ready", timeout=1).close()
                break
            except OSError:
                time.sleep(.1)
        token = post("auth/login", username="admin", password=password)["token"]
        post("auth/change-password", old_password=password, new_password=password+"x")
        token = post("auth/login", username="admin", password=password+"x")["token"]
        post("admin/accounts", name="bench", provider="custom", type="text", base_url=mock+"/v1",
             api_key="sk-mock", protocols=["openai-completions", "openai-responses"], skip_test=True,
             mappings=[dict(request_model="mini", upstream_model="mock-mini")])
        key = post("user/keys", name="bench")["key"]
        time.sleep(.35)
        results = {}
        requests = stored = 0
        for name, c, n in [("chat", 16, 180), ("stateless", 16, 100)] + scenarios:
            mode = name.split("-")[0]
            endpoint = "/chat/completions" if mode == "chat" else "/responses"
            cmd = [load, "-url", base+"/v1"+endpoint, "-c", str(c), "-n", str(n),
                   "-key", key, "-scenario", mode]
            if name != "chat":
                cmd.append("-stream")
            p = subprocess.run(cmd, capture_output=True, timeout=120)
            if p.returncode:
                raise RuntimeError("load generator failed")
            result = json.loads(p.stdout)
            if result["ok"] != n or result["failed"]:
                raise RuntimeError((name, result))
            requests += n
            if mode == "responses":
                stored += n
            if c != 16:
                results[f"{name}/{c}"] = result
    with contextlib.closing(sqlite3.connect(data / "data/db/yzapi.db")) as db:
        for table, expected in [("call_logs", requests), ("custom_tasks", stored)]:
            actual = db.execute("SELECT COUNT(*) FROM " + table).fetchone()[0]
            if actual != expected:
                raise RuntimeError((table, expected, actual))
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path, nargs="?")
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--report", type=Path)
    parser.add_argument("--report-only", action="store_true")
    args = parser.parse_args()
    if args.rounds < 1:
        parser.error("rounds must be positive")
    binaries = {"baseline": args.baseline.resolve()}
    if args.candidate:
        binaries["candidate"] = args.candidate.resolve()
    rows = {name: [] for name in binaries}
    with tempfile.TemporaryDirectory() as root:
        root = Path(root)
        for tool in ["mockupstream", "loadgen"]:
            subprocess.run(["go", "build", "-o", root/tool, "./tools/"+tool], cwd=ROOT, check=True)
        mock = addr()
        with server([root/"mockupstream", "-addr", mock, "-delay", "0"], root/"mock.log"):
            for i in range(args.rounds):
                for tag in list(binaries)[::1 if i % 2 == 0 else -1]:
                    row = {}
                    for scenarios in [
                        [("chat", 32, 6000), ("chat-sse", 32, 6000), ("stateless", 32, 6000)],
                        [("stateless", 32, 2400), ("responses", 32, 2400),
                         ("responses", 1, 500), ("stateless", 1, 500)],
                    ]:
                        with tempfile.TemporaryDirectory(dir=root) as data:
                            name = "burst-" if scenarios[0][0] == "chat" else ""
                            result = run(binaries[tag], Path(data), "http://"+mock, root/"loadgen", scenarios)
                            row.update({name+k: v for k, v in result.items()})
                    rows[tag].append(row)
                    print(tag, i+1, json.dumps(row["responses/32"]), flush=True)
    if args.report:
        args.report.write_text(json.dumps(rows, indent=2)+"\n")
    failures = []
    for scenario in rows["baseline"][0]:
        for metric in ["rps", "p50_ms", "p99_ms", "total_p99_ms"]:
            values = [statistics.median(r[scenario][metric] for r in group) for group in rows.values()]
            print(scenario, metric, *[round(v, 3) for v in values])
            if len(values) == 2:
                old, new = values
                if (metric == "rps" and new < .95*old) or (metric.endswith("p99_ms") and new > 1.1*old):
                    failures.append((scenario, metric))
    if failures:
        print("Regression review required:", failures)
        if not args.report_only:
            raise SystemExit(1)


if __name__ == "__main__":
    main()
