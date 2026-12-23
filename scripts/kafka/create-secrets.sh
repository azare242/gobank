#!/usr/bin/env bash
set -euo pipefail

namespace=gobank-kafka
name=gobank-kafka-secrets
kubectl_cmd=(kubectl)
if [[ -n "${KUBECTL_CONTEXT:-}" ]]; then
  kubectl_cmd+=(--context "$KUBECTL_CONTEXT")
fi
existing=$("${kubectl_cmd[@]}" -n "$namespace" get secret "$name" --ignore-not-found -o name)
if [[ -n "$existing" ]]; then
  echo "$name already exists in $namespace" >&2
  exit 1
fi

python3 - <<'PYTHON' | "${kubectl_cmd[@]}" create -f -
import json
import secrets

password = secrets.token_hex(32)
print(json.dumps({
    "apiVersion": "v1",
    "kind": "Secret",
    "metadata": {"name": "gobank-kafka-secrets", "namespace": "gobank-kafka"},
    "type": "Opaque",
    "stringData": {
        "POSTGRES_PASSWORD": password,
        "DB_DSN": f"postgres://events:{password}@postgres:5432/events?sslmode=disable",
    },
}))
PYTHON
