# Arbiter Playground

Compiled `.arb` decision rules, evaluated entirely in the browser via
WebAssembly — nothing leaves the page. A small top-of-funnel demo and a
GopherCon-friendly "try it live" surface.

## Run

```bash
./build.sh                 # builds arbiter.wasm + emits wasm_exec.mjs, arbiter.mjs
python3 -m http.server 8080
# open http://localhost:8080
```

`build.sh` produces three **gitignored** build artifacts next to `index.html`:

- `arbiter.wasm` — the compiled WASM module (`cmd/arbiter-wasm`)
- `wasm_exec.mjs` — browser ES module WASM runtime glue (stripped from `cmd/arbiter-wasm/wasm_exec.ts` via Node)
- `arbiter.mjs` — browser ES module Arbiter WASM runtime (stripped from `cmd/arbiter-wasm/arbiter.ts` via Node)

WASM must be served over HTTP (`file://` won't instantiate it).

## How it works

`index.html` instantiates the runtime via `ArbiterRuntime.create("arbiter.wasm")`,
then on each Evaluate it calls `rt.compile(source)` and `rt.evalGoverned(context)`
(the pure TypeScript WASM API from `cmd/arbiter-wasm/arbiter.ts`). Requires Node 22.6+ (tested on Node 26) to run `build.sh`.
