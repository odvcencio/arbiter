#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="${ARBITER_SDK_SMOKE_PORT:-18081}"
SMOKE_DIR="$(mktemp -d)"
export ARBITER_SDK_SMOKE_PORT="${PORT}"
cleanup() {
  if [[ -n "${SERVER_PID:-}" ]]; then
    kill "${SERVER_PID}" >/dev/null 2>&1 || true
    wait "${SERVER_PID}" >/dev/null 2>&1 || true
  fi
  rm -rf "${SMOKE_DIR}"
}
trap cleanup EXIT

cd "${ROOT}"
go build -o "${SMOKE_DIR}/arbiter" ./cmd/arbiter
"${SMOKE_DIR}/arbiter" serve \
  --grpc "127.0.0.1:${PORT}" \
  --status "127.0.0.1:0" \
  --bundle-file "${SMOKE_DIR}/bundles.json" \
  --overrides-file "${SMOKE_DIR}/overrides.json" \
  --audit-file "${SMOKE_DIR}/audit.jsonl" \
  >"${SMOKE_DIR}/server.stdout" 2>"${SMOKE_DIR}/server.stderr" &
SERVER_PID=$!

for _ in $(seq 1 50); do
  if grep -q "arbiter gRPC listening" "${SMOKE_DIR}/server.stdout" 2>/dev/null; then
    break
  fi
  if ! kill -0 "${SERVER_PID}" 2>/dev/null; then
    break
  fi
  sleep 0.2
done
if ! grep -q "arbiter gRPC listening" "${SMOKE_DIR}/server.stdout" || ! kill -0 "${SERVER_PID}" 2>/dev/null; then
  cat "${SMOKE_DIR}/server.stdout" "${SMOKE_DIR}/server.stderr" >&2
  exit 1
fi

export PYTHONPATH="${ROOT}/sdks/python/src"
python3 "${ROOT}/sdks/python/examples/smoke.py"

pushd "${ROOT}/sdks/node" >/dev/null
npm ci --no-audit --no-fund
node examples/smoke.js
popd >/dev/null

pushd "${ROOT}/sdks/rust" >/dev/null
cargo run --locked --quiet --example smoke
popd >/dev/null

echo "sdk smoke ok"
