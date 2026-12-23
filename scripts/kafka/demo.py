#!/usr/bin/env python3
"""Run the Assignment 4 Kafka demo steps against the gobank-kafka namespace.

Outputs only the evidence commands from docs/kafka-demo-transcript.md. Press
Enter to advance to each next step, or use --no-pause for an unattended run.
"""
import argparse
import datetime
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CONTEXT = "minikube"
NAMESPACE = "gobank-kafka"
PROFILE = "minikube"
BASE = ""
RUN = ""
NOW = ""
BROKER_ACKED = []
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def run(args, *, capture=False, check=True, input_text=None, timeout=None, env=None):
    result = subprocess.run(
        args, input=input_text, text=True, capture_output=capture,
        timeout=timeout, check=False, env=env,
    )
    if result.returncode != 0 and check:
        if capture:
            if result.stdout:
                print(result.stdout, end="", file=sys.stderr)
            if result.stderr:
                print(result.stderr, end="", file=sys.stderr)
        raise subprocess.CalledProcessError(result.returncode, args)
    return result.stdout if capture else None


def k(*args, capture=False, check=True, input_text=None, timeout=None):
    return run(
        ["kubectl", "--context", CONTEXT, "-n", NAMESPACE, *args],
        capture=capture, check=check, input_text=input_text, timeout=timeout,
    )


def kafka(command, *args, capture=False, check=True):
    return k(
        "exec", "kafka-0", "--", f"/opt/kafka/bin/kafka-{command}.sh",
        "--bootstrap-server", "kafka:9092", *args,
        capture=capture, check=check, timeout=120,
    )


def group(*args, capture=False, check=True):
    return kafka(
        "consumer-groups", "--group", "analytics-v1", *args,
        capture=capture, check=check,
    )


def db(query, show=True):
    value = k(
        "exec", "postgres-0", "--", "psql", "-X", "-U", "events", "-d", "events",
        "-Atc", query, capture=True, timeout=60,
    ).strip()
    if show:
        print(value, flush=True)
    return value


def wait_sql(expected, query):
    last = None
    for _ in range(30):
        try:
            last = db(query, show=False)
        except subprocess.SubprocessError as error:
            last = str(error)
        else:
            if last == str(expected):
                print(last, flush=True)
                return
        time.sleep(2)
    raise RuntimeError(f"Expected {expected}, last result was {last}")


def group_rows(prefix):
    return db(
        f"SELECT consumer_group, count(*) FROM processed_events "
        f"WHERE event_id LIKE '{RUN}-{prefix}-%' GROUP BY 1 ORDER BY 1;"
    )


def caught_up():
    output = ""
    for _ in range(15):
        output = group("--describe", "--offsets", capture=True)
        count = 0
        for line in output.splitlines():
            fields = line.split()
            if (len(fields) >= 6 and fields[0] == "analytics-v1"
                    and fields[1] == "bank.transactions" and fields[5] == "0"):
                count += 1
        if count == 3:
            print(output.rstrip(), flush=True)
            return
        time.sleep(2)
    if output:
        print(output.rstrip(), file=sys.stderr)
    raise RuntimeError("analytics-v1 did not catch up")


def http_request(path, payload=None, timeout=30):
    data = json.dumps(payload).encode() if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    request = urllib.request.Request(
        BASE + path, data=data, headers=headers,
        method="POST" if payload is not None else "GET",
    )
    try:
        response = OPENER.open(request, timeout=timeout)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        return response.status, response.read().decode()


def get(path, show=True):
    status, body = http_request(path)
    if status >= 400:
        raise RuntimeError(f"GET {path} returned HTTP {status}: {body}")
    if show:
        print(body.rstrip(), flush=True)
    return body


def post(path, payload, show=True, allow_error=False):
    status, body = http_request(path, payload)
    if show and body.strip():
        print(body.rstrip(), flush=True)
    if status >= 400 and not allow_error:
        raise RuntimeError(f"POST {path} returned HTTP {status}: {body}")
    return status, body


def event_payload(suffix, event_type, account, amount, sequence):
    return {
        "event_id": f"{RUN}-{suffix}",
        "transaction_id": f"{RUN}-txn-{suffix}",
        "schema_version": 1,
        "event_type": event_type,
        "account_id": f"{RUN}-{account}",
        "amount": amount,
        "currency": "USD",
        "sequence": sequence,
        "occurred_at": NOW,
    }


def batch_payload(prefix, start, end):
    return [
        {
            "event_id": f"{RUN}-{prefix}-{account}-{seq}",
            "transaction_id": f"{RUN}-txn-{prefix}-{account}-{seq}",
            "schema_version": 1,
            "event_type": "deposit",
            "account_id": f"{RUN}-{prefix}-{account}",
            "amount": 1,
            "currency": "USD",
            "sequence": seq,
            "occurred_at": NOW,
        }
        for seq in range(start, end + 1)
        for account in range(24)
    ]


def ready_deployment(name):
    k("rollout", "status", f"deployment/{name}", "--timeout=120s", timeout=130)


def direct_publish(event):
    line = (f"{event['account_id']}\t"
            f"{json.dumps(event, separators=(',', ':'))}\n")
    k(
        "exec", "-i", "kafka-0", "--",
        "/opt/kafka/bin/kafka-console-producer.sh",
        "--bootstrap-server", "kafka:9092",
        "--topic", "bank.transactions",
        "--producer-property", "acks=all",
        "--property", "parse.key=true",
        input_text=line, capture=True, timeout=60,
    )


def matched_logs(needle, second=None):
    output = k(
        "logs", "-l", "app=analytics-consumer", "--since=5m", "--tail=300",
        capture=True, timeout=60,
    )
    lines = [
        line for line in output.splitlines()
        if needle in line and (second is None or second in line)
    ]
    for line in lines:
        print(line, flush=True)
    return lines


def dlq_lines():
    result = subprocess.run(
        [
            "kubectl", "--context", CONTEXT, "-n", NAMESPACE,
            "exec", "kafka-0", "--",
            "/opt/kafka/bin/kafka-console-consumer.sh",
            "--bootstrap-server", "kafka:9092",
            "--topic", "bank.transactions.dlq",
            "--from-beginning", "--timeout-ms", "5000",
            "--property", "print.partition=true",
            "--property", "print.offset=true",
        ],
        text=True, capture_output=True, timeout=30, check=False,
    )
    needle = f'"event_id":"{RUN}-broken"'
    lines = [line for line in result.stdout.splitlines() if needle in line]
    for line in lines:
        print(line, flush=True)
    groups = set()
    for line in lines:
        if '"consumer_group":"analytics-v1"' in line:
            groups.add("analytics-v1")
        if '"consumer_group":"fraud-v1"' in line:
            groups.add("fraud-v1")
    if len(lines) != 2 or groups != {"analytics-v1", "fraud-v1"}:
        raise RuntimeError(
            f"Expected one DLQ envelope per group, found {len(lines)}: {groups}"
        )


def wait_group_empty():
    output = ""
    for _ in range(60):
        output = group("--describe", "--state", capture=True)
        if any(
            len(fields) >= 2 and fields[0] == "analytics-v1" and "Empty" in fields
            for fields in (line.split() for line in output.splitlines())
        ):
            print(output.rstrip(), flush=True)
            return
        time.sleep(1)
    if output:
        print(output.rstrip(), file=sys.stderr)
    raise RuntimeError("analytics-v1 group did not become Empty")


def workloads():
    k("get", "deployment,statefulset,pod,svc,pvc")
    k("get", "configmap", "kafka-config", "eventstream-config")
    k("get", "secret", "gobank-kafka-secrets", "-o", "name")
    kafka("topics", "--describe", "--topic", "bank.transactions")
    kafka("topics", "--describe", "--topic", "bank.transactions.dlq")
    get("/health")
    get("/ready")


def independent_outputs():
    post("/events", event_payload("large", "withdrawal", "showcase", 100000, 1))
    post("/events/batch", batch_payload("ordered", 1, 3), show=False)
    print("Accepted 72 ordered events", flush=True)
    wait_sql("2", f"SELECT count(*) FROM processed_events "
                  f"WHERE event_id='{RUN}-large';")
    wait_sql("144", f"SELECT count(*) FROM processed_events "
                    f"WHERE event_id LIKE '{RUN}-ordered-%';")
    db(f"SELECT account_id,event_count,withdrawals FROM analytics_account_totals "
       f"WHERE account_id='{RUN}-showcase';")
    db(f"SELECT account_id,event_id,rule,amount FROM fraud_alerts "
       f"WHERE account_id='{RUN}-showcase';")
    kafka("consumer-groups", "--list")
    group("--describe", "--members", "--verbose")
    kafka("consumer-groups", "--group", "fraud-v1",
          "--describe", "--members", "--verbose")
    group_rows("ordered")
    db(f"SELECT consumer_instance,partition,count(*) FROM processed_events\n"
       f"WHERE consumer_group='analytics-v1' AND event_id LIKE '{RUN}-ordered-%'\n"
       f"GROUP BY 1,2 ORDER BY 1,2;")


def ordering():
    db(f"SELECT account_id, count(DISTINCT partition) AS partitions,\n"
       f"           string_agg(right(event_id,1),'' ORDER BY \"offset\") AS sequences\n"
       f"FROM processed_events\n"
       f"WHERE consumer_group='analytics-v1' AND event_id LIKE '{RUN}-ordered-%'\n"
       f"GROUP BY account_id ORDER BY account_id;")
    row = db(
        f"SELECT partition,\"offset\" FROM processed_events\n"
        f"WHERE consumer_group='analytics-v1' AND event_id='{RUN}-ordered-0-1';",
        show=False,
    )
    partition, offset = row.split("|")
    kafka(
        "console-consumer", "--topic", "bank.transactions",
        "--partition", partition, "--offset", offset,
        "--max-messages", "1", "--timeout-ms", "5000",
        "--property", "print.key=true",
        "--property", "print.partition=true",
        "--property", "print.offset=true",
    )


def consumer_failure():
    victim = k(
        "get", "pods", "-l", "app=analytics-consumer",
        "-o", "jsonpath={.items[0].metadata.name}", capture=True,
    ).strip()
    errors = []

    def writer():
        try:
            for seq in range(4, 9):
                post("/events/batch", batch_payload("ordered", seq, seq), show=False)
                print(f"Accepted sequence {seq} for 24 accounts", flush=True)
                time.sleep(1)
        except Exception as error:
            errors.append(error)

    thread = threading.Thread(target=writer)
    thread.start()
    time.sleep(2)
    k("delete", "pod", victim, "--wait=false")
    k("get", "pods", "-l", "app=analytics-consumer")
    thread.join()
    if errors:
        raise errors[0]
    ready_deployment("analytics-consumer")
    wait_sql("384", f"SELECT count(*) FROM processed_events "
                    f"WHERE event_id LIKE '{RUN}-ordered-%';")
    group("--describe", "--members", "--verbose")
    group_rows("ordered")


def repeated_event():
    group("--describe", "--offsets")
    post("/events", event_payload("large", "withdrawal", "showcase", 100000, 1))
    caught_up()
    db(f"SELECT consumer_group,count(*) FROM processed_events "
       f"WHERE event_id='{RUN}-large' GROUP BY 1 ORDER BY 1;")
    db(f"SELECT event_count,withdrawals FROM analytics_account_totals "
       f"WHERE account_id='{RUN}-showcase';")
    if not matched_logs(f"{RUN}-large", "duplicate event"):
        raise RuntimeError("duplicate event log entry not found")


def invalid_dlq():
    broken = event_payload("broken", "deposit", "recovery", -50, 1)
    status, _ = post("/events", broken, show=False, allow_error=True)
    print(f"Producer validation HTTP {status}", flush=True)
    direct_publish(broken)
    caught_up()
    db(f"SELECT count(*) FROM processed_events "
       f"WHERE event_id='{RUN}-broken';")
    dlq_lines()


def dlq_recovery():
    corrected = event_payload("broken", "deposit", "recovery", 50, 1)
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "corrected.json"
        path.write_text(json.dumps(corrected) + "\n")
        run([
            sys.executable, str(ROOT / "scripts/kafka/recover-dlq.py"),
            "publish", BASE, str(path),
        ])
    wait_sql("2", f"SELECT count(*) FROM processed_events "
                  f"WHERE event_id='{RUN}-broken';")
    db(f"SELECT account_id,event_count,deposits FROM analytics_account_totals "
       f"WHERE account_id='{RUN}-recovery';")
    matched_logs(f"{RUN}-broken")
    metrics = get("/metrics", show=False)
    for line in metrics.splitlines():
        if ("eventstream_accepted_total" in line
                or "eventstream_error_total" in line):
            print(line, flush=True)


def offset_replay():
    caught_up()
    query = (f"SELECT coalesce(sum(event_count),0) FROM analytics_account_totals "
             f"WHERE account_id LIKE '{RUN}-%';")
    print(f"Analytics count before replay: {db(query, show=False)}", flush=True)
    k("scale", "deployment/analytics-consumer", "--replicas=0")
    k("wait", "--for=delete", "pod", "-l", "app=analytics-consumer",
      "--timeout=90s")
    wait_group_empty()
    kafka("consumer-groups", "--group", "fraud-v1", "--describe", "--offsets")
    for attempt in range(10):
        try:
            output = group(
                "--reset-offsets", "--to-earliest",
                "--topic", "bank.transactions", "--execute", capture=True,
            )
            print(output.rstrip(), flush=True)
            break
        except subprocess.CalledProcessError:
            if attempt == 9:
                raise
            time.sleep(2)
    k("scale", "deployment/analytics-consumer", "--replicas=2")
    ready_deployment("analytics-consumer")
    caught_up()
    print(f"Analytics count after replay: {db(query, show=False)}", flush=True)
    group_rows("ordered")
    kafka("consumer-groups", "--group", "fraud-v1", "--describe", "--offsets")


def broker_failure():
    global BROKER_ACKED
    kafka("topics", "--describe", "--topic", "bank.transactions")
    BROKER_ACKED = []

    def writer():
        for seq in range(1, 10):
            try:
                status, _ = post(
                    "/events/batch", batch_payload("broker", seq, seq),
                    show=False, allow_error=True,
                )
            except Exception:
                status = 0
            if 200 <= status < 300:
                BROKER_ACKED.append(seq)
                print(f"Acknowledged broker-test batch {seq}", flush=True)
            else:
                print(f"Batch {seq} received no full acknowledgement", flush=True)
            time.sleep(1)

    thread = threading.Thread(target=writer)
    thread.start()
    time.sleep(2)
    k("delete", "pod", "kafka-1", "--wait=false")
    kafka("topics", "--describe", "--topic", "bank.transactions")
    thread.join()
    k("rollout", "status", "statefulset/kafka", "--timeout=120s", timeout=130)
    kafka("topics", "--describe", "--topic", "bank.transactions")


def broker_evidence():
    acked = 24 * len(BROKER_ACKED)
    print(f"Fully acknowledged events: {acked}", flush=True)
    if acked > 0:
        sequences = ",".join(str(seq) for seq in BROKER_ACKED)
        condition = (
            f"event_id LIKE '{RUN}-broker-%' "
            f"AND substring(event_id from '[0-9]+$')::integer IN ({sequences})"
        )
        wait_sql(str(2 * acked), f"SELECT count(*) FROM processed_events "
                                 f"WHERE {condition};")
        db(f"SELECT consumer_group,count(*) FROM processed_events "
           f"WHERE {condition} GROUP BY 1 ORDER BY 1;")
    get("/ready")


STEPS = (
    ("0", workloads),
    ("1", independent_outputs),
    ("1", ordering),
    ("2", consumer_failure),
    ("3", repeated_event),
    ("4", invalid_dlq),
    ("4", dlq_recovery),
    ("5", offset_replay),
    ("6", broker_failure),
    ("6", broker_evidence),
)


def ensure_namespace_and_secret():
    def has_namespace():
        return subprocess.run(
            ["kubectl", "--context", CONTEXT, "get", "namespace", NAMESPACE],
            capture_output=True, text=True, check=False,
        ).returncode == 0

    def has_secret():
        return subprocess.run(
            ["kubectl", "--context", CONTEXT, "-n", NAMESPACE,
             "get", "secret", "gobank-kafka-secrets"],
            capture_output=True, text=True, check=False,
        ).returncode == 0

    if not has_namespace():
        # Minikube's hostPath provisioner reuses paths from a deleted namespace.
        # Clear stale database/broker data before deploying a fresh namespace.
        run(
            ["minikube", "-p", PROFILE, "ssh", "--",
             "sudo", "rm", "-rf", "/tmp/hostpath-provisioner/gobank-kafka"],
            capture=True, timeout=120,
        )
        k("apply", "-f", str(ROOT / "deploy/kafka/00-namespace.yaml"),
          capture=True, timeout=60)
    if not has_secret():
        run(
            ["bash", str(ROOT / "scripts/kafka/create-secrets.sh")],
            capture=True, timeout=60, env=dict(os.environ, KUBECTL_CONTEXT=CONTEXT),
        )
    if not has_namespace():
        raise RuntimeError(f"Namespace {NAMESPACE} was not created")
    k("apply", "-f", str(ROOT / "deploy/kafka"), capture=True, timeout=120)


def prepare(start):
    global BASE, RUN, NOW
    if start:
        run(["minikube", "-p", PROFILE, "start"], timeout=900)
    if not BASE:
        address = run(["minikube", "-p", PROFILE, "ip"], capture=True).strip()
        BASE = f"http://{address}:30090"
    ensure_namespace_and_secret()
    for deployment in ("event-producer", "analytics-consumer", "fraud-consumer"):
        k("rollout", "status", f"deployment/{deployment}",
          "--timeout=180s", capture=True, timeout=190)
    k("wait", "--for=condition=complete", "job/kafka-topics",
      "--timeout=180s", capture=True, timeout=190)
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        try:
            status, _ = http_request("/ready", timeout=5)
            if status == 200:
                break
        except OSError:
            pass
        time.sleep(1)
    else:
        raise RuntimeError(f"Producer at {BASE} is not ready")
    now = datetime.datetime.now(datetime.timezone.utc)
    RUN = f"demo-{now.strftime('%Y%m%d%H%M%S')}-{os.getpid()}"
    NOW = now.strftime("%Y-%m-%dT%H:%M:%SZ")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scene", nargs="?", default="all",
                        choices=["0", "1", "2", "3", "4", "5", "6", "all"])
    parser.add_argument("--context", default="minikube")
    parser.add_argument("--namespace", default="gobank-kafka")
    parser.add_argument("--profile", default="minikube")
    parser.add_argument("--base-url", default="",
                        help="Override the producer URL (default: Minikube IP:30090)")
    parser.add_argument("--start", action="store_true",
                        help="Run minikube -p PROFILE start first")
    parser.add_argument("--no-pause", action="store_true",
                        help="Run without waiting for Enter between steps")
    args = parser.parse_args()
    global CONTEXT, NAMESPACE, PROFILE, BASE
    CONTEXT, NAMESPACE, PROFILE = args.context, args.namespace, args.profile
    BASE = args.base_url.rstrip("/")
    prepare(args.start)
    selected = [step for step in STEPS
                if args.scene == "all" or step[0] == args.scene]
    for index, (_, action) in enumerate(selected):
        if index and not args.no_pause:
            try:
                input("\nPress Enter for next step... ")
            except EOFError:
                parser.exit(1, "\nInput closed. Use --no-pause for unattended runs.\n")
        action()


if __name__ == "__main__":
    main()
