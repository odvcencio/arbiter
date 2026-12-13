// Pure vanilla TypeScript runtime for Arbiter (in-process WASM, hot reload, source/sink/worker capabilities).
// Zero npm dependencies, erasable TypeScript syntax (runs natively in Node v22.6+/v26, Deno, Bun, and browsers).

import { createWasmHost } from "./wasm_exec.ts";
import type { WasmHost } from "./wasm_exec.ts";

export interface PolicyWarning {
  severity: number;
  message: string;
  line: number;
  col: number;
}

export interface CheckResult {
  ok: boolean;
  rules?: number;
  strategies?: number;
  flags?: number;
  warnings?: PolicyWarning[];
  error?: string;
}

export interface PolicyInfo {
  name?: string;
  loaded: boolean;
  version: number;
  checksum?: string;
  loadedAt?: string;
  rules: number;
  strategies: number;
  flags: number;
  warnings?: number;
  error?: string;
}

export interface CompiledBundleResult {
  bundle: string;
  rules: number;
  error?: string;
}

export interface MatchedRule {
  name: string;
  action: string;
  params: Record<string, unknown>;
}

export interface ArbitraceStep {
  check?: string;
  result: boolean;
  detail?: string;
  phase?: string;
  scope?: string;
  subject?: string;
  kind?: string;
  target?: string;
  disposition?: string;
}

export interface GovernedTraceResult {
  matched: MatchedRule[];
  arbitrace: ArbitraceStep[];
  error?: string;
}

export interface EvalOptions {
  bundleName?: string;
  tags?: string[];
  trace?: boolean;
  governed?: boolean;
}

export interface StrategyResult {
  strategy: string;
  outcome: string;
  selected: string;
  params?: Record<string, unknown>;
  error?: string;
}

export interface ServedVariant {
  name: string;
  values?: Record<string, unknown>;
}

export interface FlagEvaluation {
  flag: string;
  variant: ServedVariant;
  is_default: boolean;
  reason: string;
  arbitrace: ArbitraceStep[];
  error?: string;
}

export interface RuleOverride {
  KillSwitch?: boolean | null;
  Rollout?: number | null;
}

export interface FlagOverride {
  KillSwitch?: boolean | null;
}

export interface StrategyOverride {
  KillSwitch?: boolean | null;
  Rollout?: number | null;
}

export interface OverrideBundleSnapshot {
  bundle_id?: string;
  rules?: Record<string, RuleOverride>;
  flags?: Record<string, FlagOverride>;
  flag_rules?: Record<string, Record<string, { Rollout?: number | null }>>;
  strategies?: Record<string, Record<string, StrategyOverride>>;
}

export interface ExpertFact {
  type: string;
  key: string;
  fields: Record<string, unknown>;
  version?: number;
}

export interface ExpertOutcome {
  rule: string;
  name: string;
  params: Record<string, unknown>;
}

export interface SessionResult {
  outcomes: ExpertOutcome[];
  facts: ExpertFact[];
  stopReason: string;
  rounds: number;
  mutations: number;
  error?: string;
}

export interface SyncSummary {
  added: number;
  updated: number;
  retracted: number;
  changed: boolean;
}

export interface WorkflowCompileResult {
  reloaded: boolean;
  sources: string[];
  error?: string;
}

export interface WorkflowResult {
  order: string[];
  arbiters: Record<string, SessionResult>;
  error?: string;
}

export interface SourceSnapshot {
  target: string;
  alias: string;
  available: boolean;
  fact_count?: number;
  consecutive_failures?: number;
  last_error?: string;
  last_attempt_at?: string;
  last_success_at?: string;
  next_retry_at?: string;
}

export interface SinkSnapshot {
  key: string;
  alias: string;
  kind: string;
  target?: string;
  available: boolean;
  pending?: number;
  ambiguous?: number;
  consecutive_failures?: number;
  last_error?: string;
  last_attempt_at?: string;
  last_success_at?: string;
  next_retry_at?: string;
}

export interface Delivery {
  id: string;
  arbiter: string;
  worker?: string;
  handler: {
    Outcome: string;
    Where?: string;
    Kind: string;
    Target: string;
  };
  handler_key: string;
  outcome: ExpertOutcome;
  attempt: number;
  enqueued_at: string;
  last_attempt_at?: string;
  next_attempt_at?: string;
  last_error?: string;
}

export interface WorkerInvocation {
  worker: {
    Name: string;
    Kind: string;
    Target: string;
    OutputKind: string;
    Output: string;
  };
  delivery: Delivery;
}

export interface WorkerExecution {
  Facts?: ExpertFact[];
  Outcomes?: ExpertOutcome[];
}

export interface TickResult {
  workflow: WorkflowResult;
  sources?: Record<string, SourceSnapshot>;
  sinks?: Record<string, SinkSnapshot>;
  delivered?: number;
  retried?: number;
  enqueued?: number;
}

export interface CapabilitySurface {
  sources?: Array<{ scheme: string; owner: string; description?: string }>;
  sinks?: Array<{ kind: string; owner: string; description?: string }>;
  workers?: Array<{ kind: string; owner: string; description?: string }>;
  error?: string;
}

export type SourceHandler = (target: string) => ExpertFact[] | Promise<ExpertFact[]>;
export type SinkHandler = (delivery: Delivery) => void | Promise<void>;
export type WorkerHandler = (invocation: WorkerInvocation) => WorkerExecution | Promise<WorkerExecution>;

export interface WatchOptions {
  debounceMs?: number;
  policyName?: string;
  onReload?: (info: PolicyInfo) => void;
  onError?: (err: Error) => void;
}

export interface LoopOptions {
  pollMs: number;
  onTick?: (res: TickResult) => void;
  onError?: (err: Error) => void;
}

interface GlobalWasmBridge {
  arbiterCheck?: (source: string) => CheckResult;
  arbiterCompile?: (source: string, name?: string) => PolicyInfo;
  arbiterReload?: (source: string, name?: string) => PolicyInfo;
  arbiterCompileBundle?: (source: string) => CompiledBundleResult;
  arbiterLoadBundle?: (base64Bundle: string, name?: string) => PolicyInfo;
  arbiterPolicyInfo?: (name?: string) => PolicyInfo;
  arbiterListPolicies?: () => PolicyInfo[] | { error: string };
  arbiterDeletePolicy?: (name: string) => { ok?: boolean; deleted?: boolean; error?: string };

  arbiterApplyOverrides?: (jsonSnapshot: string) => { ok?: boolean; bundleId?: string; error?: string };
  arbiterSetRuleOverride?: (bundleId: string, ruleName: string, jsonOverride: string) => { ok?: boolean; error?: string };
  arbiterSetFlagOverride?: (bundleId: string, flagKey: string, jsonOverride: string) => { ok?: boolean; error?: string };
  arbiterSetStrategyOverride?: (
    bundleId: string,
    strategyName: string,
    candidateLabel: string,
    jsonOverride: string,
  ) => { ok?: boolean; error?: string };
  arbiterGetOverrides?: (bundleId?: string) => OverrideBundleSnapshot | { error: string };

  arbiterEval?: (jsonCtx: string, jsonOpts?: string) => MatchedRule[] | { error: string };
  arbiterEvalGoverned?: (jsonCtx: string, jsonOpts?: string) => MatchedRule[] | GovernedTraceResult | { error: string };
  arbiterEvalBatch?: (jsonCtxArray: string, jsonOpts?: string) => unknown[] | { error: string };
  arbiterEvalStrategy?: (name: string, jsonCtx: string, bundleName?: string) => StrategyResult;
  arbiterEvalFlag?: (key: string, jsonCtx: string, bundleName?: string) => ServedVariant | { error: string };
  arbiterExplainFlag?: (key: string, jsonCtx: string, bundleName?: string) => FlagEvaluation;
  arbiterAllFlags?: (jsonCtx: string, bundleName?: string) => Record<string, ServedVariant> | { error: string };

  arbiterStartSession?: (jsonEnv: string, jsonFacts?: string, bundleName?: string) => { sessionId: string; error?: string };
  arbiterAssertFact?: (sid: string, jsonFact: string) => { ok?: boolean; error?: string };
  arbiterRetractFact?: (sid: string, type: string, key: string) => { ok?: boolean; error?: string };
  arbiterSyncFacts?: (sid: string, jsonFacts: string) => SyncSummary | { error?: string };
  arbiterSessionFacts?: (sid: string) => ExpertFact[] | { error: string };
  arbiterRunSession?: (sid: string) => SessionResult;
  arbiterCloseSession?: (sid: string) => { ok?: boolean };

  arbiterRegisterSource?: (scheme: string, fn: (target: string) => Promise<string>, desc?: string) => { ok?: boolean; error?: string };
  arbiterRegisterSink?: (kind: string, fn: (rawDelivery: string) => Promise<void>, desc?: string) => { ok?: boolean; error?: string };
  arbiterRegisterWorker?: (kind: string, fn: (rawInvocation: string) => Promise<string>, desc?: string) => { ok?: boolean; error?: string };
  arbiterCompileWorkflow?: (source: string) => WorkflowCompileResult;
  arbiterReloadWorkflow?: (source: string) => WorkflowCompileResult;
  arbiterSetSourceFacts?: (target: string, jsonFacts: string) => { ok?: boolean; error?: string };
  arbiterRunWorkflow?: () => WorkflowResult;
  arbiterTickWorkflow?: () => Promise<TickResult>;
  arbiterDrainWorkflow?: () => Promise<{ delivered: number; retried: number }>;
  arbiterGetCapabilities?: () => CapabilitySurface;
  arbiterSourceStates?: () => Record<string, SourceSnapshot> | { error: string };
  arbiterSinkStates?: () => Record<string, SinkSnapshot> | { error: string };
  arbiterAmbiguousDeliveries?: () => Delivery[] | { error: string };
}

function encodeBase64(bytes: Uint8Array): string {
  const maybeBuffer = (globalThis as { Buffer?: { from(b: Uint8Array): { toString(enc: string): string } } }).Buffer;
  if (maybeBuffer) {
    return maybeBuffer.from(bytes).toString("base64");
  }
  let binary = "";
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary);
}

function toJSONString(input: unknown): string {
  return typeof input === "string" ? input : JSON.stringify(input);
}

function assertOk<T extends { error?: string }>(res: T): T {
  if (res && typeof res === "object" && "error" in res && res.error) {
    throw new Error(res.error);
  }
  return res;
}

function isNodeLike(): boolean {
  return typeof process !== "undefined" && process.versions != null && process.versions.node != null;
}

async function loadWasmModule(source: string | URL | Uint8Array | ArrayBuffer): Promise<WebAssembly.Module> {
  if (source instanceof Uint8Array || source instanceof ArrayBuffer) {
    const view = source instanceof Uint8Array ? source : new Uint8Array(source);
    return WebAssembly.compile(view);
  }
  if (isNodeLike()) {
    const fs = await import("node:fs/promises");
    const buf = await fs.readFile(source);
    return WebAssembly.compile(buf);
  }
  const resp = await fetch(source);
  if (!resp.ok) {
    throw new Error(`failed to fetch WASM module: ${resp.status} ${resp.statusText}`);
  }
  return WebAssembly.compileStreaming(resp);
}

export class ArbiterRuntime {
  private readonly bridge: GlobalWasmBridge;
  private readonly host: WasmHost;
  private defaultPolicySource: string | null = null;
  private workflowSource: string | null = null;

  private constructor(host: WasmHost, bridge: GlobalWasmBridge) {
    this.host = host;
    this.bridge = bridge;
  }

  /** Instantiate an in-process Arbiter WASM runtime (supports both Go and TinyGo WASM modules). */
  static async create(wasmSource: string | URL | Uint8Array | ArrayBuffer): Promise<ArbiterRuntime> {
    const mod = await loadWasmModule(wasmSource);
    const host = createWasmHost(mod);
    const instance = await WebAssembly.instantiate(mod, host.importObject);
    void host.run(instance);

    const bridge = globalThis as unknown as GlobalWasmBridge;
    if (typeof bridge.arbiterCompile !== "function") {
      throw new Error("arbiter WASM exports did not register on globalThis");
    }
    return new ArbiterRuntime(host, bridge);
  }

  get exited(): boolean {
    return this.host.exited;
  }

  // --- Policy Checking, Bundles & Atomic Multi-Policy Registry ---

  check(source: string): CheckResult {
    return this.bridge.arbiterCheck!(source);
  }

  compile(source: string, name?: string): PolicyInfo {
    const info = assertOk(this.bridge.arbiterCompile!(source, name));
    if (!name || name === "default") {
      this.defaultPolicySource = source;
    }
    return info;
  }

  /**
   * Atomically compile and swap the active policy snapshot (rules, strategies, flags, expert rules).
   * If compilation fails, the previous snapshot remains active and an Error is thrown.
   * Also reloads any compiled continuous workflow when `name` is omitted/"default" and arbiter blocks exist.
   */
  reload(source: string, name?: string): PolicyInfo {
    const prevSource = this.defaultPolicySource;
    const info = assertOk(this.bridge.arbiterReload!(source, name));
    const isDefault = !name || name === "default";
    if (isDefault && (this.workflowSource !== null || /\barbiter\s+[A-Za-z_][A-Za-z0-9_]*\s*\{/.test(source))) {
      const wfRes = this.bridge.arbiterReloadWorkflow!(source);
      if (wfRes.error) {
        if (prevSource !== null) {
          this.bridge.arbiterReload!(prevSource, name);
        }
        throw new Error(wfRes.error);
      }
      this.workflowSource = source;
    }
    if (isDefault) {
      this.defaultPolicySource = source;
    }
    return info;
  }

  compileBundle(source: string): CompiledBundleResult {
    return assertOk(this.bridge.arbiterCompileBundle!(source));
  }

  loadBundle(bundle: string | Uint8Array, name?: string): PolicyInfo {
    const b64 = typeof bundle === "string" ? bundle : encodeBase64(bundle);
    return assertOk(this.bridge.arbiterLoadBundle!(b64, name));
  }

  policyInfo(name?: string): PolicyInfo {
    return this.bridge.arbiterPolicyInfo!(name);
  }

  listPolicies(): PolicyInfo[] {
    const res = this.bridge.arbiterListPolicies!();
    if (!Array.isArray(res) && res.error) {
      throw new Error(res.error);
    }
    return res as PolicyInfo[];
  }

  deletePolicy(name: string): boolean {
    const res = assertOk(this.bridge.arbiterDeletePolicy!(name));
    return Boolean(res.deleted);
  }

  // --- Live Runtime Overrides ---

  applyOverrides(snapshot: string | OverrideBundleSnapshot): { ok?: boolean; bundleId?: string } {
    return assertOk(this.bridge.arbiterApplyOverrides!(toJSONString(snapshot)));
  }

  setRuleOverride(bundleId: string, ruleName: string, override: RuleOverride): void {
    assertOk(this.bridge.arbiterSetRuleOverride!(bundleId, ruleName, toJSONString(override)));
  }

  setFlagOverride(bundleId: string, flagKey: string, override: FlagOverride): void {
    assertOk(this.bridge.arbiterSetFlagOverride!(bundleId, flagKey, toJSONString(override)));
  }

  setStrategyOverride(bundleId: string, strategyName: string, candidateLabel: string, override: StrategyOverride): void {
    assertOk(this.bridge.arbiterSetStrategyOverride!(bundleId, strategyName, candidateLabel, toJSONString(override)));
  }

  getOverrides(bundleId?: string): OverrideBundleSnapshot {
    return assertOk(this.bridge.arbiterGetOverrides!(bundleId) as OverrideBundleSnapshot & { error?: string });
  }

  // --- Stateless Evaluation, Batch Evaluation & Feature Flags ---

  eval(context: string | Record<string, unknown>, opts?: EvalOptions): MatchedRule[] {
    const optsJSON = opts ? toJSONString(opts) : undefined;
    const res = this.bridge.arbiterEval!(toJSONString(context), optsJSON);
    if (!Array.isArray(res) && res.error) {
      throw new Error(res.error);
    }
    return res as MatchedRule[];
  }

  evalGoverned(context: string | Record<string, unknown>, opts?: Omit<EvalOptions, "trace">): MatchedRule[] {
    const optsJSON = opts ? toJSONString(opts) : undefined;
    const res = this.bridge.arbiterEvalGoverned!(toJSONString(context), optsJSON);
    if (!Array.isArray(res) && "error" in res && res.error) {
      throw new Error(res.error);
    }
    return res as MatchedRule[];
  }

  evalGovernedWithTrace(
    context: string | Record<string, unknown>,
    opts: Omit<EvalOptions, "trace"> = {},
  ): GovernedTraceResult {
    const res = this.bridge.arbiterEvalGoverned!(toJSONString(context), toJSONString({ ...opts, trace: true }));
    if (!Array.isArray(res) && "error" in res && res.error) {
      throw new Error(res.error);
    }
    return res as GovernedTraceResult;
  }

  evalBatch<T = MatchedRule[]>(
    contexts: Array<Record<string, unknown>>,
    opts: EvalOptions = {},
  ): T[] {
    const res = this.bridge.arbiterEvalBatch!(toJSONString(contexts), toJSONString(opts));
    if (!Array.isArray(res) && res.error) {
      throw new Error(res.error);
    }
    return res as T[];
  }

  evalStrategy(name: string, context: string | Record<string, unknown>, bundleName?: string): StrategyResult {
    return assertOk(this.bridge.arbiterEvalStrategy!(name, toJSONString(context), bundleName));
  }

  evalFlag(flagKey: string, context: string | Record<string, unknown>, bundleName?: string): ServedVariant {
    const res = this.bridge.arbiterEvalFlag!(flagKey, toJSONString(context), bundleName);
    if ("error" in res && res.error) {
      throw new Error(res.error);
    }
    return res as ServedVariant;
  }

  explainFlag(flagKey: string, context: string | Record<string, unknown>, bundleName?: string): FlagEvaluation {
    return assertOk(this.bridge.arbiterExplainFlag!(flagKey, toJSONString(context), bundleName));
  }

  allFlags(context: string | Record<string, unknown>, bundleName?: string): Record<string, ServedVariant> {
    const res = this.bridge.arbiterAllFlags!(toJSONString(context), bundleName);
    if ("error" in res && typeof res.error === "string" && res.error) {
      throw new Error(res.error);
    }
    return res as Record<string, ServedVariant>;
  }

  // --- Expert Inference Sessions ---

  startSession(
    envelope: string | Record<string, unknown>,
    initialFacts?: string | ExpertFact[],
    bundleName?: string,
  ): string {
    const envJSON = toJSONString(envelope);
    const factsJSON = initialFacts === undefined ? undefined : toJSONString(initialFacts);
    const res = assertOk(this.bridge.arbiterStartSession!(envJSON, factsJSON, bundleName));
    return res.sessionId;
  }

  assertFact(sessionId: string, fact: string | ExpertFact): void {
    assertOk(this.bridge.arbiterAssertFact!(sessionId, toJSONString(fact)));
  }

  retractFact(sessionId: string, factType: string, factKey: string): void {
    assertOk(this.bridge.arbiterRetractFact!(sessionId, factType, factKey));
  }

  syncFacts(sessionId: string, facts: string | ExpertFact[]): SyncSummary {
    const res = this.bridge.arbiterSyncFacts!(sessionId, toJSONString(facts));
    if ("error" in res && res.error) {
      throw new Error(res.error);
    }
    return res as SyncSummary;
  }

  sessionFacts(sessionId: string): ExpertFact[] {
    const res = this.bridge.arbiterSessionFacts!(sessionId);
    if (!Array.isArray(res) && res.error) {
      throw new Error(res.error);
    }
    return res as ExpertFact[];
  }

  runSession(sessionId: string): SessionResult {
    return assertOk(this.bridge.arbiterRunSession!(sessionId));
  }

  closeSession(sessionId: string): void {
    this.bridge.arbiterCloseSession!(sessionId);
  }

  // --- In-Process Source / Sink / Worker Capabilities & Workflows ---

  registerSource(scheme: string, handler: SourceHandler, description = ""): this {
    assertOk(
      this.bridge.arbiterRegisterSource!(
        scheme,
        async (target: string) => JSON.stringify((await handler(target)) ?? []),
        description,
      ),
    );
    return this;
  }

  registerSink(kind: string, handler: SinkHandler, description = ""): this {
    assertOk(
      this.bridge.arbiterRegisterSink!(
        kind,
        async (rawDelivery: string) => {
          const delivery = JSON.parse(rawDelivery) as Delivery;
          await handler(delivery);
        },
        description,
      ),
    );
    return this;
  }

  registerWorker(kind: string, handler: WorkerHandler, description = ""): this {
    assertOk(
      this.bridge.arbiterRegisterWorker!(
        kind,
        async (rawInvocation: string) => {
          const invocation = JSON.parse(rawInvocation) as WorkerInvocation;
          const out = await handler(invocation);
          return JSON.stringify(out ?? {});
        },
        description,
      ),
    );
    return this;
  }

  compileWorkflow(source: string): WorkflowCompileResult {
    const res = assertOk(this.bridge.arbiterCompileWorkflow!(source));
    this.workflowSource = source;
    return res;
  }

  reloadWorkflow(source: string): WorkflowCompileResult {
    const res = assertOk(this.bridge.arbiterReloadWorkflow!(source));
    this.workflowSource = source;
    return res;
  }

  setSourceFacts(target: string, facts: string | ExpertFact[]): void {
    assertOk(this.bridge.arbiterSetSourceFacts!(target, toJSONString(facts)));
  }

  runWorkflow(): WorkflowResult {
    return assertOk(this.bridge.arbiterRunWorkflow!());
  }

  tickWorkflow(): Promise<TickResult> {
    return this.bridge.arbiterTickWorkflow!();
  }

  drainWorkflow(): Promise<{ delivered: number; retried: number }> {
    return this.bridge.arbiterDrainWorkflow!();
  }

  capabilities(): CapabilitySurface {
    return assertOk(this.bridge.arbiterGetCapabilities!());
  }

  sourceStates(): Record<string, SourceSnapshot> {
    const res = this.bridge.arbiterSourceStates!();
    if ("error" in res && typeof res.error === "string" && res.error) {
      throw new Error(res.error);
    }
    return res as Record<string, SourceSnapshot>;
  }

  sinkStates(): Record<string, SinkSnapshot> {
    const res = this.bridge.arbiterSinkStates!();
    if ("error" in res && typeof res.error === "string" && res.error) {
      throw new Error(res.error);
    }
    return res as Record<string, SinkSnapshot>;
  }

  ambiguousDeliveries(): Delivery[] {
    const res = this.bridge.arbiterAmbiguousDeliveries!();
    if (!Array.isArray(res) && res.error) {
      throw new Error(res.error);
    }
    return res as Delivery[];
  }

  // --- Node / Server Hot-Reload & Scheduling Helpers ---

  async loadFile(filePath: string, policyName?: string): Promise<PolicyInfo> {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(filePath, "utf8");
    return this.reload(source, policyName);
  }

  async watchFile(filePath: string, options: WatchOptions = {}): Promise<() => void> {
    const fs = await import("node:fs");
    const fsp = await import("node:fs/promises");
    const path = await import("node:path");

    const absPath = path.resolve(filePath);
    const dir = path.dirname(absPath);
    const base = path.basename(absPath);
    const debounceMs = options.debounceMs ?? 50;

    let timer: ReturnType<typeof setTimeout> | null = null;
    let closed = false;
    let lastSource = "";

    const triggerReload = async (): Promise<void> => {
      if (closed) return;
      try {
        const nextSource = await fsp.readFile(absPath, "utf8");
        if (nextSource === lastSource) return;
        const info = this.reload(nextSource, options.policyName);
        lastSource = nextSource;
        options.onReload?.(info);
      } catch (err) {
        options.onError?.(err instanceof Error ? err : new Error(String(err)));
      }
    };

    try {
      lastSource = await fsp.readFile(absPath, "utf8");
    } catch {
      // Initial file may be created later.
    }

    const watcher = fs.watch(dir, (_eventType, filename) => {
      if (closed) return;
      if (filename && filename.toString() !== base) return;
      if (timer) clearTimeout(timer);
      timer = setTimeout(() => {
        void triggerReload();
      }, debounceMs);
    });

    return () => {
      closed = true;
      if (timer) clearTimeout(timer);
      watcher.close();
    };
  }

  startLoop(options: LoopOptions): { stop: () => void } {
    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | null = null;

    const schedule = (): void => {
      if (stopped) return;
      timer = setTimeout(async () => {
        if (stopped) return;
        try {
          const res = await this.tickWorkflow();
          options.onTick?.(res);
        } catch (err) {
          options.onError?.(err instanceof Error ? err : new Error(String(err)));
        } finally {
          schedule();
        }
      }, options.pollMs);
    };

    schedule();
    return {
      stop: () => {
        stopped = true;
        if (timer) clearTimeout(timer);
      },
    };
  }
}
