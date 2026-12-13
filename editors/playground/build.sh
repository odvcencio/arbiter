#!/usr/bin/env bash
# Build the Arbiter WASM playground into this directory.
#
#   ./build.sh && python3 -m http.server 8080   # then open http://localhost:8080
#
# Produces (gitignored) build artifacts alongside index.html:
#   arbiter.wasm   — the compiled WASM module
#   wasm_exec.mjs  — browser-ready ES module WASM runtime glue
#   arbiter.mjs    — browser-ready ES module Arbiter WASM runtime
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

echo "emitting wasm_exec.mjs + arbiter.mjs…"
node - "$repo_root/cmd/arbiter-wasm" <<'NODE'
import fs from "node:fs";
import path from "node:path";
import { stripTypeScriptTypes } from "node:module";

const srcDir = process.argv[2];
for (const name of ["wasm_exec", "arbiter"]) {
  const tsSource = fs.readFileSync(path.join(srcDir, `${name}.ts`), "utf8");
  let jsSource = stripTypeScriptTypes(tsSource, { mode: "strip" });
  if (name === "arbiter") {
    jsSource = jsSource.replace('"./wasm_exec.ts"', '"./wasm_exec.mjs"');
  }
  fs.writeFileSync(`./${name}.mjs`, jsSource, "utf8");
}
NODE

echo "done. serve this directory over HTTP (file:// won't load WASM):"
echo "  python3 -m http.server 8080"
