export * from "../../cmd/arbiter-wasm/arbiter.ts";
export { Go } from "../../cmd/arbiter-wasm/wasm_exec.ts";

import { ArbiterRuntime } from "../../cmd/arbiter-wasm/arbiter.ts";

export function defaultWasmPath(): string {
  const maybeProcess = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process;
  if (maybeProcess?.env?.ARBITER_WASM_PATH) {
    return maybeProcess.env.ARBITER_WASM_PATH;
  }
  const wasmURL = new URL("./wasm/arbiter.wasm", import.meta.url);
  if (wasmURL.protocol === "file:") {
    return decodeURIComponent(wasmURL.pathname);
  }
  return wasmURL.href;
}

export async function createRuntime(wasmSource: string | URL | Uint8Array | ArrayBuffer = defaultWasmPath()): Promise<ArbiterRuntime> {
  return ArbiterRuntime.create(wasmSource);
}
