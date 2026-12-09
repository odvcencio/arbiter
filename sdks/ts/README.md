# Arbiter TypeScript Runtime (Zero JS / Zero npm)

Pure vanilla TypeScript in-process WASM runtime for Arbiter — no `package.json`,
no `node_modules`, no bundler, and no JS files. Runs directly in Node v22.6+/v26+,
Deno, and Bun.

## Build WASM

```bash
./build-wasm.sh   # builds ./wasm/arbiter.wasm
```

## Usage

```ts
import { createRuntime } from "./arbiter.ts";

const runtime = await createRuntime();

runtime
  .registerSource("kafka", async (target) => [
    { type: "Order", key: "ord-1", fields: { target, total: 250 } },
  ])
  .registerSink("slack", async (delivery) => {
    console.log("deliver", delivery.outcome.name, delivery.handler.Target);
  });

await runtime.loadFile("./orders.arb");
const stopWatch = await runtime.watchFile("./orders.arb");
const loop = runtime.startLoop({ pollMs: 5000 });
```

Run the end-to-end verification script:

```bash
node examples/runtime.ts
```
