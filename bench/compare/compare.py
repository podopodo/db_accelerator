"""Compares applications and SQL load with and without the accelerator in Docker.

Usage: python bench/compare/compare.py <test>... [--out FILE]

Tests: latency connections requests slow_requests transactions tpcc wordpress bookstack all
Results are added to FILE. "clean" removes the containers and their data.
"""
import json
import os
import pathlib
import re
import statistics
import subprocess
import sys
import threading
import time

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
PASSWORD, ROOT_PASSWORD = "bench-only-password", "bench-only-root"
HOSTS = {"direct": ("db", "3306"), "accel": ("accelerator", "3307")}


# tags: benchmark_runner
def run(*command, check=True, timeout=600, text=None):
    done = subprocess.run([str(part) for part in command], capture_output=True, text=True, encoding="utf8", errors="replace",
                          timeout=timeout, input=text, cwd=HERE, env={**os.environ, "MSYS_NO_PATHCONV": "1"})
    if check and done.returncode:
        raise SystemExit(f"{' '.join(map(str, command))[:300]}\n{(done.stdout + done.stderr)[-2000:]}")
    return done.stdout + done.stderr


# tags: benchmark_runner
def compose(app, *arguments, check=True, text=None, **limits):
    os.environ.update({name: str(value) for name, value in limits.items()})
    return run("docker", "compose", "-f", f"{app}.compose.yaml", *arguments, check=check, text=text)


# tags: benchmark_runner
def up(app, **limits):
    compose(app, "up", "-d", "--wait", **limits)


# tags: benchmark_runner
def sql(app, query):
    client = "mariadb" if app == "bookstack" else "mysql"
    out = run("docker", "exec", f"dba-bench-{app}-db-1", client, "-uroot", f"-p{ROOT_PASSWORD}", "-N", "-B", "bench", "-e", query)
    return "\n".join(line for line in out.splitlines() if "Using a password" not in line)


# tags: benchmark_runner
def status(app, name):
    schema = "information_schema" if app == "bookstack" else "performance_schema"
    return int(sql(app, f"SELECT variable_value FROM {schema}.global_status WHERE variable_name = '{name}'"))


# only leaves one path to the database. The accelerator keeps idle connections
# open, and these would take slots from the direct side while that is measured.
# tags: benchmark_runner
def only(app, side):
    container = f"dba-bench-{app}-accelerator-1"
    if side == "direct":
        run("docker", "stop", container)
        expected = 2 if app == "bookstack" else 1  # this query, and the queue worker of BookStack
        for _ in range(100):
            if status(app, "Threads_connected") <= expected:
                return
            time.sleep(.1)
        raise SystemExit(f"{app}: something else still uses the database")
    if "true" not in run("docker", "inspect", container, "--format", "{{.State.Running}}"):
        run("docker", "start", container)
        while "healthy" != run("docker", "inspect", container, "--format", "{{.State.Health.Status}}").strip():
            time.sleep(.1)


# last_result returns the JSON a container printed after the word RESULT.
# tags: benchmark_runner
def last_result(out):
    found = re.findall(r"^RESULT (.*)$", out, re.M)
    if not found:
        raise SystemExit(out[-2000:])
    return json.loads(found[-1])


# sysbench runs one load and returns its rate, errors and latency percentiles.
# tags: benchmark_sql
def sysbench(side, script, threads, seconds, *options, command="run"):
    host, port = HOSTS[side]
    out = run("docker", "run", "--rm", "--network", "dba-bench-sql_default", "--cpus", "6", "--ulimit", "nofile=65536:65536",
              "--sysctl", "net.ipv4.ip_local_port_range=1024 65535", *[part for name in ("request.lua", "prepared.lua") for part in ("-v", f"{HERE.as_posix()}/{name}:/{name}:ro")], "severalnines/sysbench",
              "sysbench", script, f"--mysql-host={host}", f"--mysql-port={port}", "--mysql-user=bench", f"--mysql-password={PASSWORD}", "--mysql-db=bench",
              f"--threads={threads}", f"--time={seconds}", "--events=0", "--histogram=on", "--table_size=50000", *options, command, check=False)
    if command != "run":
        return out
    finished = re.search(r"transactions: +(\d+) +\(([\d.]+) per sec", out) or re.search(r"total number of events: +(\d+)()", out)
    if not finished or "FATAL" in out and "FAILED" not in out:
        why = re.search(r"FATAL: .*?(error \d+.*|Too many.*)", out)
        return {"refused": why.group(1) if why else out[-300:]}
    buckets = [(float(value), int(count)) for value, count in re.findall(r"^ *([\d.]+) \|\**\s+(\d+)$", out, re.M)]
    total, result = sum(count for _, count in buckets), {"events": int(finished.group(1)), "per_second": round(int(finished.group(1)) / seconds, 1)}
    for name, share in (("median_ms", .5), ("p95_ms", .95), ("p99_ms", .99)):
        seen = 0
        for value, count in buckets:
            seen += count
            if seen >= total * share:
                result[name] = value
                break
    failures = re.findall(r"FAILED (\d+) (.*)", out)
    result["failed"] = sum(int(count) for count, _ in failures)
    result["good_per_second"] = round((result["events"] - result["failed"]) / seconds, 1)
    if failures:
        why = re.search(r"FATAL: (error \d+: .*)", out)
        result["first_error"] = why.group(1) if why else failures[0][1]
    return result


# tags: benchmark_sql
def start_sql(**limits):
    up("sql", **{"DB_CONNECTIONS": 151, "POOL": 50, **limits})
    sql("sql", f"ALTER USER bench IDENTIFIED WITH mysql_native_password BY '{PASSWORD}'; SET GLOBAL sync_binlog = 1")
    if sql("sql", "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'bench' AND table_name = 'sbtest1'").strip() == "0":
        sysbench("direct", "oltp_read_write", 1, 0, command="prepare")


# latency measures how much longer one statement, transaction or request takes.
# tags: benchmark_sql, benchmark_latency
def latency():
    start_sql()
    loads = {
        "one read, 1 client": ("oltp_point_select", 1), "one read, 16 clients": ("oltp_point_select", 16),
        "prepare, read, close, 1 client": ("/prepared.lua", 1), "prepare, read, close, 16 clients": ("/prepared.lua", 16),
        "transaction with 18 statements, 1 client": ("oltp_read_write", 1), "transaction with 18 statements, 16 clients": ("oltp_read_write", 16),
        "connect, read, write in a transaction, leave, 1 client": ("/request.lua", 1), "connect, read, write in a transaction, leave, 16 clients": ("/request.lua", 16),
    }
    runs = {name: {side: [] for side in HOSTS} for name in loads}
    for turn in range(5):  # the disk of a PC may stall for seconds, so many short turns
        for name, (script, threads) in loads.items():
            for side in list(HOSTS)[:: 1 if turn % 2 else -1]:
                extra = ("--reads=1", "--other_work=0") if script == "/request.lua" else ()
                runs[name][side].append(sysbench(side, script, threads, 3, *extra))
    middle = lambda rows: {key: round(statistics.median(row[key] for row in rows), 3) for key in ("median_ms", "p95_ms", "p99_ms", "per_second")}
    return {name: {side: middle(rows) for side, rows in sides.items()} for name, sides in runs.items()}


# connections keeps more and more clients connected that share the same load.
# tags: benchmark_sql, benchmark_capacity
def connections():
    start_sql()
    result = []
    for clients in (100, 150, 200, 1000, 5000):
        row = {"clients": clients}
        for side in HOSTS:
            only("sql", side)
            row[side] = sysbench(side, "oltp_read_write", clients, 10, "--rate=200")
            if side == "accel":
                row["database_connections"] = status("sql", "Threads_connected") - 1
        result.append(row)
        print(json.dumps(row), flush=True)
    return result


# requests raises the number of web requests per second until some fail.
# tags: benchmark_sql, benchmark_capacity
def requests(other_work, pools, rates):
    result = []
    for pool in pools:
        start_sql(POOL=pool)
        for rate in rates:
            row = {"requests_per_second": rate, "pool": pool}
            for side in HOSTS if pool == 50 else ("accel",):
                only("sql", side)
                row[side] = sysbench(side, "/request.lua", 3000, 10, f"--rate={rate}", f"--other_work={other_work}")
            result.append(row)
            print(json.dumps(row), flush=True)
    return result


# transactions runs the checker while connections are killed and servers crash.
# tags: benchmark_transactions, fault_injection
def transactions():
    result = {}
    for side in HOSTS:
        start_sql()
        only("sql", side)
        host, port = HOSTS[side]
        crashes = ["db", "accelerator", "db"] if side == "accel" else ["db", "db"]

        # tags: benchmark_transactions, fault_injection
        def crash():
            for service in crashes:
                time.sleep(10)
                run("docker", "kill", f"dba-bench-sql-{service}-1")
                run("docker", "start", f"dba-bench-sql-{service}-1")

        faults = threading.Thread(target=crash)
        faults.start()
        out = run("docker", "run", "--rm", "--network", "dba-bench-sql_default", "--cpus", "4", "-e", f"PASSWORD={PASSWORD}", "-e", f"ROOT_PASSWORD={ROOT_PASSWORD}",
                  "dba-bench-tools", "ledger", "-address", f"{host}:{port}", "-length", "50s", check=False)
        faults.join()
        result[side] = {"crashed": crashes, **last_result(out)}
        print(side, json.dumps(result[side]), flush=True)
    return result


# tpcc runs the TPC-C order benchmark and its consistency checks, except for
# number 11, which is only true before the first order.
# tags: benchmark_transactions
def tpcc():
    start_sql()
    sql("sql", "DROP DATABASE IF EXISTS tpcc; CREATE DATABASE tpcc; GRANT ALL ON tpcc.* TO bench")

    # tags: benchmark_transactions
    def tool(side, *arguments):
        host, port = HOSTS[side]
        return run("docker", "run", "--rm", "--network", "dba-bench-sql_default", "--cpus", "4", "dba-bench-tools", "go-tpc", "tpcc", *arguments,
                   "-H", host, "-P", port, "-U", "bench", "-p", PASSWORD, "-D", "tpcc", "--warehouses", "4", check=False)

    # tags: benchmark_transactions
    def consistent():
        out = tool("direct", "check", "-T", "4")
        done = len(re.findall("begin to check warehouse", out))
        good = done == 4 * 11 and "failed" not in out.lower()
        return {"consistent": good, "checks": done, **({} if good else {"check": out[-400:]})}

    tool("direct", "prepare", "-T", "4", "--no-check")
    # Without this index one of the checks takes hours on MySQL.
    sql("sql", "CREATE INDEX customer_history ON tpcc.history (h_c_w_id, h_c_d_id, h_c_id)")
    sql("sql", "ANALYZE TABLE " + ", ".join(f"tpcc.{table}" for table in ("customer", "district", "history", "new_order", "order_line", "orders", "stock", "warehouse")))
    result = {"warehouses": 4, "clients": 32}
    for side in ("direct", "accel", "accel", "direct"):
        out = tool(side, "run", "-T", "32", "--time", "20s", "--ignore-error")
        orders = re.search(r"tpmC: ([\d.]+)", out)
        errors = sum(int(count) for count in re.findall(r"\[Summary\] \w+_ERR .*?Count: (\d+)", out))
        result.setdefault(side, []).append({"orders_per_minute": float(orders.group(1)) if orders else out[-500:], "errors": errors, **consistent()})
        print(side, json.dumps(result[side][-1]), flush=True)
    # A check that cannot fail proves nothing.
    sql("sql", "UPDATE tpcc.warehouse SET w_ytd = w_ytd + 1 WHERE w_id = 1")
    result["check_finds_a_wrong_row"] = not consistent()["consistent"]
    return result


# k6 lets visitors use one or both sites and returns what they saw.
# tags: benchmark_web
def k6(app, sides, **settings):
    values = [item for name, value in {"APP": app, "SIDES": ",".join(sides), **settings}.items() for item in ("-e", f"{name}={value}")]
    out = run("docker", "run", "--rm", "--network", f"dba-bench-{app}_default", "--cpus", "3", "-v", f"{HERE.as_posix()}/web.js:/web.js:ro",
              *values, "grafana/k6", "run", "--quiet", "--no-usage-report", "/web.js", check=False)
    result = last_result(out)
    if any(site["good_pages"] + site["failed"] == 0 for site in result.values()):
        raise SystemExit(f"the visitors did nothing:\n{out[:2000]}")
    return result


# tags: benchmark_web
def wait_for_sites(app, path):
    for side in HOSTS:
        for _ in range(120):
            if run("docker", "exec", f"dba-bench-{app}-{side}-1", "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-H", "Host: bench.test", f"http://127.0.0.1{path}", check=False).strip() == "200":
                break
            time.sleep(1)
        else:
            raise SystemExit(f"{app} ({side}) does not answer")


# tags: benchmark_web
def saved(app, name):
    where = f"wp_posts WHERE post_title = 'Bench {name}'" if app == "wordpress" else f"comments WHERE html LIKE '%Bench {name}<%'"
    return int(sql(app, f"SELECT COUNT(*) FROM {where}"))


# forget removes what visitors wrote. Otherwise pages get longer with every
# measurement, and the side that comes second has more work.
# tags: benchmark_web
def forget(app):
    sql(app, "DELETE FROM wp_posts WHERE post_title LIKE 'Bench %'" if app == "wordpress" else "DELETE FROM comments; DELETE FROM activities")


# tags: benchmark_web, wordpress
def install_wordpress():
    wait_for_sites("wordpress", "/wp-admin/install.php")  # the containers copy WordPress first
    wp = lambda *arguments, text=None: compose("wordpress", "run", "--rm", "-T", "setup", "wp", *arguments, text=text)
    wp("core", "install", "--url=http://bench.test", "--title=Bench", "--admin_user=admin", "--admin_password=bench-only-admin", "--admin_email=admin@example.com", "--skip-email")
    wp("post", "generate", "--count=100", "--post_content", text="Lorem ipsum dolor sit amet, consectetur adipiscing elit. " * 60)
    wait_for_sites("wordpress", "/")


# tags: benchmark_web, bookstack
def install_bookstack():
    wait_for_sites("bookstack", "/login")
    secret = run("docker", "exec", "dba-bench-bookstack-accel-1", "php", "-r", 'echo password_hash("bench-only-secret", PASSWORD_BCRYPT);').strip()
    sql("bookstack", f"INSERT INTO api_tokens (name, token_id, secret, user_id, expires_at, created_at, updated_at) VALUES ('bench', 'bench-token', '{secret}', 1, '2099-01-01', NOW(), NOW())")


# website compares one application: page times, visitors at once, a restart.
# tags: benchmark_web
def website(app, steps):
    result = {}
    compose(app, "--profile", "*", "down", "-v")  # results must not depend on earlier runs
    up(app, DB_CONNECTIONS=151, POOL=50)
    install_wordpress() if app == "wordpress" else install_bookstack()
    wait_for_sites(app, "/login" if app == "bookstack" else "/")
    k6(app, HOSTS, RATE=3, SECONDS=5, RUN="warm")
    result["light load, 5 pages per second"] = k6(app, HOSTS, RATE=5, SECONDS=30, RUN="light")
    print(app, json.dumps(result), flush=True)

    # tags: benchmark_web, fault_injection
    def restart():
        time.sleep(10)
        run("docker", "restart", "-t", "10", f"dba-bench-{app}-db-1")

    outage = threading.Thread(target=restart)
    outage.start()
    result["database restart, 10 pages per second"] = k6(app, HOSTS, RATE=10, SECONDS=25, RUN="restart")
    outage.join()
    print(app, json.dumps(result["database restart, 10 pages per second"]), flush=True)

    up(app, DB_CONNECTIONS=30, POOL=20)
    result["visitors, database limited to 30 connections"] = rows = []
    for visitors in steps:
        row = {"visitors": visitors}
        for side in HOSTS:
            only(app, side)
            forget(app)
            name = f"{side}-{visitors}-{int(time.time())}"
            row[side] = k6(app, [side], VISITORS=visitors, PAUSE=2, SECONDS=12, RUN=name)[side]
            row[side]["saved_in_database"] = saved(app, name)
        rows.append(row)
        print(app, json.dumps(row), flush=True)
    return result


# tags: benchmark_runner
def environment():
    info = json.loads(run("docker", "info", "--format", '{"cpus": {{.NCPU}}, "memory_bytes": {{.MemTotal}}, "docker": "{{.ServerVersion}}", "kernel": "{{.KernelVersion}}"}'))
    images = ("mysql:8.4", "mariadb:11", "wordpress:php8.2-apache", "lscr.io/linuxserver/bookstack:latest", "severalnines/sysbench", "grafana/k6")
    info["images"] = {name: run("docker", "image", "inspect", name, "--format", "{{index .RepoDigests 0}}", check=False).strip().split("@")[-1] for name in images}
    info["commit"] = run("git", "rev-parse", "--short", "HEAD").strip()
    return info


# tags: benchmark_runner
def main():
    arguments = sys.argv[1:]
    out = ROOT / "tmp" / "compare.json"
    if "--out" in arguments:
        at = arguments.index("--out")
        out = pathlib.Path(arguments[at + 1]).resolve()
        del arguments[at:at + 2]
    tests = {
        "latency": latency, "connections": connections,
        "requests": lambda: requests(100, (50, 140), (500, 1000, 1100, 1200, 1300, 1500, 2000, 3000, 4000, 5000)),
        "slow_requests": lambda: requests(300, (50,), (200, 300, 350, 400, 500, 1000, 2000, 3000)),
        "transactions": transactions, "tpcc": tpcc,
        "wordpress": lambda: website("wordpress", (25, 50, 100, 200, 400)), "bookstack": lambda: website("bookstack", (50, 100, 200, 400, 600)),
    }
    if arguments == ["clean"]:
        for app in ("sql", "wordpress", "bookstack"):
            compose(app, "--profile", "*", "down", "-v")
        return
    names = list(tests) if arguments == ["all"] else arguments
    if not names or any(name not in tests for name in names):
        raise SystemExit(__doc__)
    compose("sql", "build", "-q", "accelerator")
    run("docker", "build", "-q", "-t", "dba-bench-tools", "-f", "tools.Dockerfile", str(ROOT))
    for name in names:
        began = time.time()
        for app in {"sql", "wordpress", "bookstack"} - {name if name in ("wordpress", "bookstack") else "sql"}:
            compose(app, "stop")  # memory, and no disturbance
        result = tests[name]()
        report = json.loads(out.read_text("utf8")) if out.exists() else {}
        report["environment"], report[name] = environment(), result
        report.setdefault("commits", {})[name] = report["environment"].pop("commit")
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_text(json.dumps(report, indent=1) + "\n", "utf8", newline="\n")
        print(f"{name}: {time.time() - began:.0f} s, saved in {out}", flush=True)


if __name__ == "__main__":
    main()
