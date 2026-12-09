#!/usr/bin/env bash
# Build the Arbiter WASM playground into this directory.
#
#   ./build.sh && python3 -m http.server 8080   # then open http://localhost:8080
#
# Produces (gitignored) build artifacts alongside index.html:
#   arbiter.wasm   — the compiled WASM module
#   wasm_exec.ts   — pure TypeScript WASM runtime glue
#   arbiter.ts     — pure TypeScript Arbiter WASM runtime
set -euo pipefail
cd "$(dirname "$0")"

repo_root="$(git rev-parse --show-toplevel)"

echo "building arbiter.wasm…"
GOOS=js GOARCH=wasm go build \
  -tags grammar_blobs_external \
  -trimpath \
  -ldflags="-s -w" \
  -o arbiter.wasm \
  "$repo_root/cmd/arbiter-wasm"

echo "copying wasm_exec.ts + arbiter.ts…"
cp "$repo_root/cmd/arbiter-wasm/wasm_exec.ts" ./wasm_exec.ts
cp "$repo_root/cmd/arbiter-wasm/arbiter.ts" ./arbiter.ts

echo "done. serve this directory over HTTP (file:// won't load WASM):"
echo "  python3 -m http.server 8080"
