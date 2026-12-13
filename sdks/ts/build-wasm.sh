#!/usr/bin/env bash
# Build the shrunk Arbiter WASM runtime for the pure TypeScript SDK.
#
#   ./build-wasm.sh   # produces ./wasm/arbiter.wasm
#
# Defaults to TinyGo when installed (for ~8.4 MiB raw / ~2.0 MiB brotli and ~26ms
# boot / ~12ms per 1000-batch eval). Set ARBITER_WASM_COMPILER=go to build with
# standard Go js/wasm instead.
set -euo pipefail
cd "$(dirname "$0")"

repo="$(git rev-parse --show-toplevel 2>/dev/null || (cd ../.. && pwd))"
mkdir -p wasm

compiler="${ARBITER_WASM_COMPILER:-auto}"
if [[ "$compiler" == "auto" ]]; then
  if command -v tinygo >/dev/null 2>&1; then
    compiler="tinygo"
  else
    compiler="go"
  fi
fi

if [[ "$compiler" == "tinygo" ]]; then
  echo "building wasm/arbiter.wasm with tinygo…"
  tinygo build \
    -target wasm \
    -no-debug \
    -opt=1 \
    -interp-timeout 15s \
    -tags grammar_blobs_external \
    -o wasm/arbiter.wasm \
    "$repo/cmd/arbiter-wasm"
  if command -v python3 >/dev/null 2>&1; then
    python3 - <<'PY'
data = open("wasm/arbiter.wasm", "rb").read()
out = bytearray(data[:8])
i = 8
while i < len(data):
    start = i
    sec_id = data[i]; i += 1
    size = 0; shift = 0
    while True:
        b = data[i]; i += 1
        size |= (b & 0x7f) << shift
        if not (b & 0x80):
            break
        shift += 7
    payload_start = i
    i += size
    if sec_id == 0:
        nlen = data[payload_start]
        name = data[payload_start + 1 : payload_start + 1 + nlen].decode("utf-8", "replace")
        if name == "name":
            continue
    out.extend(data[start:i])
open("wasm/arbiter.wasm", "wb").write(out)
PY
  fi
else
  echo "building wasm/arbiter.wasm with go…"
  GOOS=js GOARCH=wasm go build \
    -tags grammar_blobs_external \
    -trimpath \
    -ldflags="-s -w" \
    -o wasm/arbiter.wasm \
    "$repo/cmd/arbiter-wasm"
fi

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
