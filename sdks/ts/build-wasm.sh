#!/usr/bin/env bash
# Build the shrunk Arbiter WASM runtime for the pure TypeScript SDK.
#
#   ./build-wasm.sh   # produces ./wasm/arbiter.wasm
#
# Zero npm dependencies and zero JS files. Run directly with Node v22.6+/v26,
# Deno, or Bun via `node examples/runtime.ts`.
set -euo pipefail
cd "$(dirname "$0")"

repo="$(git rev-parse --show-toplevel)"
mkdir -p wasm

echo "building wasm/arbiter.wasm…"
GOOS=js GOARCH=wasm go build \
  -tags grammar_blobs_external \
  -trimpath \
  -ldflags="-s -w" \
  -o wasm/arbiter.wasm \
  "$repo/cmd/arbiter-wasm"

raw_bytes=$(wc -c < wasm/arbiter.wasm)
echo "raw: ${raw_bytes} bytes"
if command -v gzip >/dev/null 2>&1; then
  gz_bytes=$(gzip -9 -c wasm/arbiter.wasm | wc -c)
  echo "gzip -9: ${gz_bytes} bytes"
fi
if command -v brotli >/dev/null 2>&1; then
  br_bytes=$(brotli -q 11 -c wasm/arbiter.wasm | wc -c)
  echo "brotli -11: ${br_bytes} bytes"
fi

echo "done — run: node examples/runtime.ts"
