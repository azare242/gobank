#!/usr/bin/env python3
"""Read a Kafka dead letter by partition and offset, or submit a corrected event."""

import argparse
import json
import subprocess
import sys
import urllib.error
import urllib.request
from pathlib import Path


def inspect(partition, offset):
    result = subprocess.run(
        [
            "kubectl", "-n", "gobank-kafka", "exec", "kafka-0", "--",
            "/opt/kafka/bin/kafka-console-consumer.sh",
            "--bootstrap-server", "kafka:9092",
            "--topic", "bank.transactions.dlq",
            "--partition", str(partition), "--offset", str(offset),
            "--property", "print.offset=true",
            "--max-messages", "1", "--timeout-ms", "5000",
        ],
        check=True,
        capture_output=True,
        text=True,
    )
    prefix, _, value = result.stdout.strip().partition("\t")
    if prefix != f"Offset:{offset}" or not value:
        raise ValueError(f"no dead letter at partition {partition}, offset {offset}")
    print(json.dumps(json.loads(value), indent=2, ensure_ascii=False))


def publish(producer, event_file):
    event = json.loads(event_file.read_text(encoding="utf-8"))
    if not isinstance(event, dict) or not event.get("event_id"):
        raise ValueError("corrected event must specify an event_id for safe retries")
    request = urllib.request.Request(
        producer.rstrip("/") + "/events",
        data=json.dumps(event).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(request, timeout=30) as response:
        print(response.read().decode().rstrip())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    inspect_parser = commands.add_parser("inspect")
    inspect_parser.add_argument("partition", type=int)
    inspect_parser.add_argument("offset", type=int)
    publish_parser = commands.add_parser(
        "publish", help="Use a fresh event_id if the original ID was already processed.",
    )
    publish_parser.add_argument("producer", help="Producer base URL")
    publish_parser.add_argument("event_file", type=Path)
    args = parser.parse_args()
    try:
        if args.command == "inspect":
            inspect(args.partition, args.offset)
        else:
            publish(args.producer, args.event_file)
    except urllib.error.HTTPError as error:
        print(error.read().decode(), file=sys.stderr)
        return 1
    except subprocess.CalledProcessError as error:
        print(error.stderr or error, file=sys.stderr)
        return 1
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
