export * from "../../cmd/arbiter-wasm/arbiter.ts";
export { Go } from "../../cmd/arbiter-wasm/wasm_exec.ts";

import { ArbiterRuntime } from "../../cmd/arbiter-wasm/arbiter.ts";
import { fileURLToPath } from "node:url";
import path from "node:path";

export function defaultWasmPath(): string {
  if (process.env.ARBITER_WASM_PATH) {
    return process.env.ARBITER_WASM_PATH;
  }
  const here = path.dirname(fileURLToPath(import.meta.url));
  return path.join(here, "wasm", "arbiter.wasm");
}

export async function createRuntime(wasmSource: string | URL | Uint8Array | ArrayBuffer = defaultWasmPath()): Promise<ArbiterRuntime> {
  return ArbiterRuntime.create(wasmSource);
}
