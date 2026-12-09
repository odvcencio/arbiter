// Pure TypeScript WebAssembly host glue for both standard Go (js/wasm) and TinyGo (wasm/wasi).
// Zero npm dependencies, erasable TypeScript syntax (runs natively in Node v22.6+/v26, Deno, Bun, and browsers).

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8");

function enosys(): Error & { code: string } {
  const err = new Error("not implemented") as Error & { code: string };
  err.code = "ENOSYS";
  return err;
}

function ensureHostPolyfills(): void {
  const g = globalThis as Record<string, unknown>;

  if (!g.fs) {
    let outputBuf = "";
    g.fs = {
      constants: {
        O_WRONLY: -1,
        O_RDWR: -1,
        O_CREAT: -1,
        O_TRUNC: -1,
        O_APPEND: -1,
        O_EXCL: -1,
        O_DIRECTORY: -1,
      },
      writeSync(_fd: number, buf: Uint8Array): number {
        outputBuf += decoder.decode(buf);
        const nl = outputBuf.lastIndexOf("\n");
        if (nl !== -1) {
          console.log(outputBuf.substring(0, nl));
          outputBuf = outputBuf.substring(nl + 1);
        }
        return buf.length;
      },
      write(
        fd: number,
        buf: Uint8Array,
        offset: number,
        length: number,
        position: number | null,
        callback: (err: Error | null, written?: number) => void,
      ): void {
        if (offset !== 0 || length !== buf.length || position !== null) {
          callback(enosys());
          return;
        }
        const n = (g.fs as { writeSync(fd: number, buf: Uint8Array): number }).writeSync(fd, buf);
        callback(null, n);
      },
      chmod(_p: string, _m: number, cb: (e: Error) => void) { cb(enosys()); },
      chown(_p: string, _u: number, _g: number, cb: (e: Error) => void) { cb(enosys()); },
      close(_fd: number, cb: (e: Error) => void) { cb(enosys()); },
      fchmod(_fd: number, _m: number, cb: (e: Error) => void) { cb(enosys()); },
      fchown(_fd: number, _u: number, _g: number, cb: (e: Error) => void) { cb(enosys()); },
      fstat(_fd: number, cb: (e: Error) => void) { cb(enosys()); },
      fsync(_fd: number, cb: (e: Error | null) => void) { cb(null); },
      ftruncate(_fd: number, _l: number, cb: (e: Error) => void) { cb(enosys()); },
      lchown(_p: string, _u: number, _g: number, cb: (e: Error) => void) { cb(enosys()); },
      link(_p: string, _l: string, cb: (e: Error) => void) { cb(enosys()); },
      lstat(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      mkdir(_p: string, _m: number, cb: (e: Error) => void) { cb(enosys()); },
      open(_p: string, _f: number, _m: number, cb: (e: Error) => void) { cb(enosys()); },
      read(_fd: number, _b: Uint8Array, _o: number, _l: number, _pos: number, cb: (e: Error) => void) { cb(enosys()); },
      readdir(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      readlink(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      rename(_f: string, _t: string, cb: (e: Error) => void) { cb(enosys()); },
      rmdir(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      stat(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      symlink(_p: string, _l: string, cb: (e: Error) => void) { cb(enosys()); },
      truncate(_p: string, _l: number, cb: (e: Error) => void) { cb(enosys()); },
      unlink(_p: string, cb: (e: Error) => void) { cb(enosys()); },
      utimes(_p: string, _a: number, _m: number, cb: (e: Error) => void) { cb(enosys()); },
    };
  }

  if (!g.process) {
    g.process = {
      getuid() { return -1; },
      getgid() { return -1; },
      geteuid() { return -1; },
      getegid() { return -1; },
      getgroups() { throw enosys(); },
      pid: -1,
      ppid: -1,
      umask() { throw enosys(); },
      cwd() { throw enosys(); },
      chdir() { throw enosys(); },
    };
  }

  if (!g.path) {
    g.path = {
      resolve(...pathSegments: string[]) {
        return pathSegments.join("/");
      },
    };
  }

  if (!globalThis.crypto) {
    throw new Error("globalThis.crypto is not available, polyfill required (crypto.getRandomValues only)");
  }
  if (!globalThis.performance) {
    throw new Error("globalThis.performance is not available, polyfill required (performance.now only)");
  }
}

export interface WasmHost {
  exited: boolean;
  importObject: WebAssembly.Imports;
  run(instance: WebAssembly.Instance): Promise<void>;
  _makeFuncWrapper(id: number): (...args: unknown[]) => unknown;
}

interface GoWasmExports {
  mem: WebAssembly.Memory;
  getsp(): number;
  run(argc: number, argv: number): void;
  resume(): void;
  testExport0?: () => void;
  testExport?: (a: number, b: number) => number;
}

export class Go implements WasmHost {
  argv: string[];
  env: Record<string, string>;
  exit: (code: number) => void;
  exited = false;
  importObject: WebAssembly.Imports;

  private mem!: DataView;
  private _inst!: WebAssembly.Instance;
  private _values: unknown[] = [];
  private _goRefCounts: number[] = [];
  private _ids = new Map<unknown, number>();
  private _idPool: number[] = [];
  private _exitPromise: Promise<void>;
  private _resolveExitPromise!: () => void;
  private _pendingEvent: { id: number; this: unknown; args: IArguments; result?: unknown } | null = null;
  private _scheduledTimeouts = new Map<number, ReturnType<typeof setTimeout>>();
  private _nextCallbackTimeoutID = 1;

  constructor() {
    ensureHostPolyfills();
    this.argv = ["js"];
    this.env = {};
    this.exit = (code: number) => {
      if (code !== 0) {
        console.warn("exit code:", code);
      }
    };
    this._exitPromise = new Promise<void>((resolve) => {
      this._resolveExitPromise = resolve;
    });

    const getExports = (): GoWasmExports => this._inst.exports as unknown as GoWasmExports;

    const setInt64 = (addr: number, v: number): void => {
      this.mem.setUint32(addr + 0, v, true);
      this.mem.setUint32(addr + 4, Math.floor(v / 4294967296), true);
    };

    const getInt64 = (addr: number): number => {
      const low = this.mem.getUint32(addr + 0, true);
      const high = this.mem.getInt32(addr + 4, true);
      return low + high * 4294967296;
    };

    const loadValue = (addr: number): unknown => {
      const f = this.mem.getFloat64(addr, true);
      if (f === 0) {
        return undefined;
      }
      if (!Number.isNaN(f)) {
        return f;
      }
      const id = this.mem.getUint32(addr, true);
      return this._values[id];
    };

    const storeValue = (addr: number, v: unknown): void => {
      const nanHead = 0x7ff80000;

      if (typeof v === "number" && v !== 0) {
        if (Number.isNaN(v)) {
          this.mem.setUint32(addr + 4, nanHead, true);
          this.mem.setUint32(addr, 0, true);
          return;
        }
        this.mem.setFloat64(addr, v, true);
        return;
      }

      if (v === undefined) {
        this.mem.setFloat64(addr, 0, true);
        return;
      }

      let id = this._ids.get(v);
      if (id === undefined) {
        id = this._idPool.pop();
        if (id === undefined) {
          id = this._values.length;
        }
        this._values[id] = v;
        this._goRefCounts[id] = 0;
        this._ids.set(v, id);
      }
      this._goRefCounts[id]++;
      let typeFlag = 0;
      switch (typeof v) {
        case "object":
          if (v !== null) {
            typeFlag = 1;
          }
          break;
        case "string":
          typeFlag = 2;
          break;
        case "symbol":
          typeFlag = 3;
          break;
        case "function":
          typeFlag = 4;
          break;
      }
      this.mem.setUint32(addr + 4, nanHead | typeFlag, true);
      this.mem.setUint32(addr, id, true);
    };

    const loadSlice = (addr: number): Uint8Array => {
      const array = getInt64(addr + 0);
      const len = getInt64(addr + 8);
      return new Uint8Array(getExports().mem.buffer, array, len);
    };

    const loadSliceOfValues = (addr: number): unknown[] => {
      const array = getInt64(addr + 0);
      const len = getInt64(addr + 8);
      const a = new Array<unknown>(len);
      for (let i = 0; i < len; i++) {
        a[i] = loadValue(array + i * 8);
      }
      return a;
    };

    const loadString = (addr: number): string => {
      const saddr = getInt64(addr + 0);
      const len = getInt64(addr + 8);
      return decoder.decode(new DataView(getExports().mem.buffer, saddr, len));
    };

    const testCallExport = (a: number, b: number): number => {
      const exports = getExports();
      exports.testExport0?.();
      return exports.testExport ? exports.testExport(a, b) : 0;
    };

    const timeOrigin = Date.now() - performance.now();
    const g = globalThis as Record<string, unknown>;

    this.importObject = {
      _gotest: {
        add: (a: number, b: number) => a + b,
        callExport: testCallExport,
      },
      gojs: {
        "runtime.wasmExit": (sp: number) => {
          sp >>>= 0;
          const code = this.mem.getInt32(sp + 8, true);
          this.exited = true;
          this._values = [];
          this._goRefCounts = [];
          this._ids.clear();
          this._idPool = [];
          this.exit(code);
        },
        "runtime.wasmWrite": (sp: number) => {
          sp >>>= 0;
          const fd = getInt64(sp + 8);
          const p = getInt64(sp + 16);
          const n = this.mem.getInt32(sp + 24, true);
          const fsObj = g.fs as { writeSync(fd: number, buf: Uint8Array): number };
          fsObj.writeSync(fd, new Uint8Array(getExports().mem.buffer, p, n));
        },
        "runtime.resetMemoryDataView": (sp: number) => {
          sp >>>= 0;
          this.mem = new DataView(getExports().mem.buffer);
        },
        "runtime.nanotime1": (sp: number) => {
          sp >>>= 0;
          setInt64(sp + 8, (timeOrigin + performance.now()) * 1000000);
        },
        "runtime.walltime": (sp: number) => {
          sp >>>= 0;
          const msec = Date.now();
          setInt64(sp + 8, msec / 1000);
          this.mem.setInt32(sp + 16, (msec % 1000) * 1000000, true);
        },
        "runtime.scheduleTimeoutEvent": (sp: number) => {
          sp >>>= 0;
          const id = this._nextCallbackTimeoutID++;
          this._scheduledTimeouts.set(
            id,
            setTimeout(() => {
              this._resume();
              while (this._scheduledTimeouts.has(id)) {
                console.warn("scheduleTimeoutEvent: missed timeout event");
                this._resume();
              }
            }, getInt64(sp + 8)),
          );
          this.mem.setInt32(sp + 16, id, true);
        },
        "runtime.clearTimeoutEvent": (sp: number) => {
          sp >>>= 0;
          const id = this.mem.getInt32(sp + 8, true);
          clearTimeout(this._scheduledTimeouts.get(id));
          this._scheduledTimeouts.delete(id);
        },
        "runtime.getRandomData": (sp: number) => {
          sp >>>= 0;
          crypto.getRandomValues(loadSlice(sp + 8));
        },
        "syscall/js.finalizeRef": (sp: number) => {
          sp >>>= 0;
          const id = this.mem.getUint32(sp + 8, true);
          this._goRefCounts[id]--;
          if (this._goRefCounts[id] === 0) {
            const v = this._values[id];
            this._values[id] = null;
            this._ids.delete(v);
            this._idPool.push(id);
          }
        },
        "syscall/js.stringVal": (sp: number) => {
          sp >>>= 0;
          storeValue(sp + 24, loadString(sp + 8));
        },
        "syscall/js.valueGet": (sp: number) => {
          sp >>>= 0;
          const result = Reflect.get(loadValue(sp + 8) as object, loadString(sp + 16));
          sp = getExports().getsp() >>> 0;
          storeValue(sp + 32, result);
        },
        "syscall/js.valueSet": (sp: number) => {
          sp >>>= 0;
          Reflect.set(loadValue(sp + 8) as object, loadString(sp + 16), loadValue(sp + 32));
        },
        "syscall/js.valueDelete": (sp: number) => {
          sp >>>= 0;
          Reflect.deleteProperty(loadValue(sp + 8) as object, loadString(sp + 16));
        },
        "syscall/js.valueIndex": (sp: number) => {
          sp >>>= 0;
          storeValue(sp + 24, Reflect.get(loadValue(sp + 8) as object, getInt64(sp + 16)));
        },
        "syscall/js.valueSetIndex": (sp: number) => {
          sp >>>= 0;
          Reflect.set(loadValue(sp + 8) as object, getInt64(sp + 16), loadValue(sp + 24));
        },
        "syscall/js.valueCall": (sp: number) => {
          sp >>>= 0;
          try {
            const v = loadValue(sp + 8) as object;
            const m = Reflect.get(v, loadString(sp + 16)) as (...args: unknown[]) => unknown;
            const args = loadSliceOfValues(sp + 32);
            const result = Reflect.apply(m, v, args);
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 56, result);
            this.mem.setUint8(sp + 64, 1);
          } catch (err) {
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 56, err);
            this.mem.setUint8(sp + 64, 0);
          }
        },
        "syscall/js.valueInvoke": (sp: number) => {
          sp >>>= 0;
          try {
            const v = loadValue(sp + 8) as (...args: unknown[]) => unknown;
            const args = loadSliceOfValues(sp + 16);
            const result = Reflect.apply(v, undefined, args);
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 40, result);
            this.mem.setUint8(sp + 48, 1);
          } catch (err) {
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 40, err);
            this.mem.setUint8(sp + 48, 0);
          }
        },
        "syscall/js.valueNew": (sp: number) => {
          sp >>>= 0;
          try {
            const v = loadValue(sp + 8) as new (...args: unknown[]) => unknown;
            const args = loadSliceOfValues(sp + 16);
            const result = Reflect.construct(v, args);
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 40, result);
            this.mem.setUint8(sp + 48, 1);
          } catch (err) {
            sp = getExports().getsp() >>> 0;
            storeValue(sp + 40, err);
            this.mem.setUint8(sp + 48, 0);
          }
        },
        "syscall/js.valueLength": (sp: number) => {
          sp >>>= 0;
          const val = loadValue(sp + 8) as { length: number };
          setInt64(sp + 16, parseInt(String(val.length), 10));
        },
        "syscall/js.valuePrepareString": (sp: number) => {
          sp >>>= 0;
          const str = encoder.encode(String(loadValue(sp + 8)));
          storeValue(sp + 16, str);
          setInt64(sp + 24, str.length);
        },
        "syscall/js.valueLoadString": (sp: number) => {
          sp >>>= 0;
          const str = loadValue(sp + 8) as Uint8Array;
          loadSlice(sp + 16).set(str);
        },
        "syscall/js.valueInstanceOf": (sp: number) => {
          sp >>>= 0;
          const v = loadValue(sp + 8);
          const t = loadValue(sp + 16) as new (...args: unknown[]) => unknown;
          this.mem.setUint8(sp + 24, v instanceof t ? 1 : 0);
        },
        "syscall/js.copyBytesToGo": (sp: number) => {
          sp >>>= 0;
          const dst = loadSlice(sp + 8);
          const src = loadValue(sp + 32);
          if (!(src instanceof Uint8Array || src instanceof Uint8ClampedArray)) {
            this.mem.setUint8(sp + 48, 0);
            return;
          }
          const toCopy = src.subarray(0, dst.length);
          dst.set(toCopy);
          setInt64(sp + 40, toCopy.length);
          this.mem.setUint8(sp + 48, 1);
        },
        "syscall/js.copyBytesToJS": (sp: number) => {
          sp >>>= 0;
          const dst = loadValue(sp + 8);
          const src = loadSlice(sp + 16);
          if (!(dst instanceof Uint8Array || dst instanceof Uint8ClampedArray)) {
            this.mem.setUint8(sp + 48, 0);
            return;
          }
          const toCopy = src.subarray(0, dst.length);
          dst.set(toCopy);
          setInt64(sp + 40, toCopy.length);
          this.mem.setUint8(sp + 48, 1);
        },
        debug: (value: unknown) => {
          console.log(value);
        },
      },
    };
  }

  async run(instance: WebAssembly.Instance): Promise<void> {
    if (!(instance instanceof WebAssembly.Instance)) {
      throw new Error("Go.run: WebAssembly.Instance expected");
    }
    this._inst = instance;
    const exports = this._inst.exports as unknown as GoWasmExports;
    this.mem = new DataView(exports.mem.buffer);
    this._values = [NaN, 0, null, true, false, globalThis, this];
    this._goRefCounts = new Array<number>(this._values.length).fill(Infinity);
    this._ids = new Map<unknown, number>([
      [0, 1],
      [null, 2],
      [true, 3],
      [false, 4],
      [globalThis, 5],
      [this, 6],
    ]);
    this._idPool = [];
    this.exited = false;

    let offset = 4096;
    const strPtr = (str: string): number => {
      const ptr = offset;
      const bytes = encoder.encode(str + "\0");
      new Uint8Array(this.mem.buffer, offset, bytes.length).set(bytes);
      offset += bytes.length;
      if (offset % 8 !== 0) {
        offset += 8 - (offset % 8);
      }
      return ptr;
    };

    const argc = this.argv.length;
    const argvPtrs: number[] = [];
    for (const arg of this.argv) {
      argvPtrs.push(strPtr(arg));
    }
    argvPtrs.push(0);

    const keys = Object.keys(this.env).sort();
    for (const key of keys) {
      argvPtrs.push(strPtr(`${key}=${this.env[key]}`));
    }
    argvPtrs.push(0);

    const argv = offset;
    for (const ptr of argvPtrs) {
      this.mem.setUint32(offset, ptr, true);
      this.mem.setUint32(offset + 4, 0, true);
      offset += 8;
    }

    const wasmMinDataAddr = 4096 + 8192;
    if (offset >= wasmMinDataAddr) {
      throw new Error("total length of command line and environment variables exceeds limit");
    }

    exports.run(argc, argv);
    if (this.exited) {
      this._resolveExitPromise();
    }
    await this._exitPromise;
  }

  private _resume(): void {
    if (this.exited) {
      throw new Error("Go program has already exited");
    }
    const exports = this._inst.exports as unknown as GoWasmExports;
    exports.resume();
    if (this.exited) {
      this._resolveExitPromise();
    }
  }

  _makeFuncWrapper(id: number): (...args: unknown[]) => unknown {
    const go = this;
    return function (this: unknown) {
      const event: { id: number; this: unknown; args: IArguments; result?: unknown } = {
        id,
        this: this,
        args: arguments,
      };
      go._pendingEvent = event;
      go._resume();
      return event.result;
    };
  }
}

interface TinyGoWasmExports {
  memory: WebAssembly.Memory;
  _start?: () => void;
  _initialize?: () => void;
  resume(): void;
  go_scheduler(): void;
}

const tinygoWasmExit = {};

export class TinyGo implements WasmHost {
  exited = false;
  exitCode = 0;
  importObject: WebAssembly.Imports;

  private _inst!: WebAssembly.Instance;
  private _values: unknown[] = [];
  private _goRefCounts: number[] = [];
  private _ids = new Map<unknown, bigint>();
  private _idPool: bigint[] = [];
  private _resolveExitPromise!: () => void;
  private _pendingEvent: { id: number; this: unknown; args: IArguments; result?: unknown } | null = null;

  constructor() {
    ensureHostPolyfills();
    const reinterpretBuf = new DataView(new ArrayBuffer(8));
    let logLine: number[] = [];

    const getExports = (): TinyGoWasmExports => this._inst.exports as unknown as TinyGoWasmExports;
    const mem = (): DataView => new DataView(getExports().memory.buffer);

    const unboxValue = (vRef: bigint): unknown => {
      reinterpretBuf.setBigInt64(0, vRef, true);
      const f = reinterpretBuf.getFloat64(0, true);
      if (f === 0) {
        return undefined;
      }
      if (!Number.isNaN(f)) {
        return f;
      }
      const id = Number(vRef & 0xffffffffn);
      return this._values[id];
    };

    const loadValue = (addr: number): unknown => {
      const vRef = mem().getBigUint64(addr, true);
      return unboxValue(vRef);
    };

    const boxValue = (v: unknown): bigint => {
      const nanHead = 0x7ff80000n;

      if (typeof v === "number") {
        if (Number.isNaN(v)) {
          return nanHead << 32n;
        }
        if (v === 0) {
          return (nanHead << 32n) | 1n;
        }
        reinterpretBuf.setFloat64(0, v, true);
        return reinterpretBuf.getBigInt64(0, true);
      }

      switch (v) {
        case undefined:
          return 0n;
        case null:
          return (nanHead << 32n) | 2n;
        case true:
          return (nanHead << 32n) | 3n;
        case false:
          return (nanHead << 32n) | 4n;
      }

      let id = this._ids.get(v);
      if (id === undefined) {
        id = this._idPool.pop();
        if (id === undefined) {
          id = BigInt(this._values.length);
        }
        const idx = Number(id);
        this._values[idx] = v;
        this._goRefCounts[idx] = 0;
        this._ids.set(v, id);
      }
      const idx = Number(id);
      this._goRefCounts[idx] = (this._goRefCounts[idx] ?? 0) + 1;
      let typeFlag = 1n;
      switch (typeof v) {
        case "string":
          typeFlag = 2n;
          break;
        case "symbol":
          typeFlag = 3n;
          break;
        case "function":
          typeFlag = 4n;
          break;
      }
      return id | ((nanHead | typeFlag) << 32n);
    };

    const storeValue = (addr: number, v: unknown): void => {
      mem().setBigUint64(addr, boxValue(v), true);
    };

    const loadSlice = (array: number, len: number): Uint8Array => {
      return new Uint8Array(getExports().memory.buffer, array, len);
    };

    const loadSliceOfValues = (array: number, len: number): unknown[] => {
      const a = new Array<unknown>(len);
      for (let i = 0; i < len; i++) {
        a[i] = loadValue(array + i * 8);
      }
      return a;
    };

    const loadString = (ptr: number, len: number): string => {
      return decoder.decode(new DataView(getExports().memory.buffer, ptr, len));
    };

    const timeOrigin = Date.now() - performance.now();
    const wasiEBADF = 8;
    const wasiENOSYS = 52;

    const gojs: Record<string, WebAssembly.ImportValue> = {
      "runtime.ticks": () => BigInt(Math.floor((timeOrigin + performance.now()) * 1e6)),
      "runtime.sleepTicks": (timeout: bigint) => {
        setTimeout(() => {
          if (this.exited) return;
          try {
            getExports().go_scheduler();
          } catch (e) {
            if (e !== tinygoWasmExit) throw e;
          }
        }, Number(timeout) / 1e6);
      },
      "syscall/js.finalizeRef": (vRef: bigint) => {
        const idBig = vRef & 0xffffffffn;
        const id = Number(idBig);
        if (this._goRefCounts[id] !== undefined) {
          this._goRefCounts[id]--;
          if (this._goRefCounts[id] === 0) {
            const v = this._values[id];
            this._values[id] = null;
            this._ids.delete(v);
            this._idPool.push(idBig);
          }
        }
      },
      "syscall/js.stringVal": (valuePtr: number, valueLen: number) => {
        valuePtr >>>= 0;
        return boxValue(loadString(valuePtr, valueLen));
      },
      "syscall/js.valueGet": (vRef: bigint, pPtr: number, pLen: number) => {
        const prop = loadString(pPtr, pLen);
        const v = unboxValue(vRef) as object;
        return boxValue(Reflect.get(v, prop));
      },
      "syscall/js.valueSet": (vRef: bigint, pPtr: number, pLen: number, xRef: bigint) => {
        Reflect.set(unboxValue(vRef) as object, loadString(pPtr, pLen), unboxValue(xRef));
      },
      "syscall/js.valueDelete": (vRef: bigint, pPtr: number, pLen: number) => {
        Reflect.deleteProperty(unboxValue(vRef) as object, loadString(pPtr, pLen));
      },
      "syscall/js.valueIndex": (vRef: bigint, i: number) => {
        return boxValue(Reflect.get(unboxValue(vRef) as object, i));
      },
      "syscall/js.valueSetIndex": (vRef: bigint, i: number, xRef: bigint) => {
        Reflect.set(unboxValue(vRef) as object, i, unboxValue(xRef));
      },
      "syscall/js.valueCall": (retAddr: number, vRef: bigint, mPtr: number, mLen: number, argsPtr: number, argsLen: number, _argsCap: number) => {
        const v = unboxValue(vRef) as object;
        const name = loadString(mPtr, mLen);
        const args = loadSliceOfValues(argsPtr, argsLen);
        try {
          const m = Reflect.get(v, name) as (...a: unknown[]) => unknown;
          storeValue(retAddr, Reflect.apply(m, v, args));
          mem().setUint8(retAddr + 8, 1);
        } catch (err) {
          storeValue(retAddr, err);
          mem().setUint8(retAddr + 8, 0);
        }
      },
      "syscall/js.valueInvoke": (retAddr: number, vRef: bigint, argsPtr: number, argsLen: number, _argsCap: number) => {
        try {
          const v = unboxValue(vRef) as (...a: unknown[]) => unknown;
          const args = loadSliceOfValues(argsPtr, argsLen);
          storeValue(retAddr, Reflect.apply(v, undefined, args));
          mem().setUint8(retAddr + 8, 1);
        } catch (err) {
          storeValue(retAddr, err);
          mem().setUint8(retAddr + 8, 0);
        }
      },
      "syscall/js.valueNew": (retAddr: number, vRef: bigint, argsPtr: number, argsLen: number, _argsCap: number) => {
        const v = unboxValue(vRef) as new (...a: unknown[]) => unknown;
        const args = loadSliceOfValues(argsPtr, argsLen);
        try {
          storeValue(retAddr, Reflect.construct(v, args));
          mem().setUint8(retAddr + 8, 1);
        } catch (err) {
          storeValue(retAddr, err);
          mem().setUint8(retAddr + 8, 0);
        }
      },
      "syscall/js.valueLength": (vRef: bigint) => {
        return (unboxValue(vRef) as { length: number }).length;
      },
      "syscall/js.valuePrepareString": (retAddr: number, vRef: bigint) => {
        const str = encoder.encode(String(unboxValue(vRef)));
        storeValue(retAddr, str);
        mem().setInt32(retAddr + 8, str.length, true);
      },
      "syscall/js.valueLoadString": (vRef: bigint, slicePtr: number, sliceLen: number, _sliceCap: number) => {
        const str = unboxValue(vRef) as Uint8Array;
        loadSlice(slicePtr, sliceLen).set(str);
      },
      "syscall/js.valueInstanceOf": (vRef: bigint, tRef: bigint) => {
        return unboxValue(vRef) instanceof (unboxValue(tRef) as new (...a: unknown[]) => unknown);
      },
      "syscall/js.copyBytesToGo": (retAddr: number, destAddr: number, destLen: number, _destCap: number, srcRef: bigint) => {
        const dst = loadSlice(destAddr, destLen);
        const src = unboxValue(srcRef);
        if (!(src instanceof Uint8Array || src instanceof Uint8ClampedArray)) {
          mem().setUint8(retAddr + 4, 0);
          return;
        }
        const toCopy = src.subarray(0, dst.length);
        dst.set(toCopy);
        mem().setUint32(retAddr, toCopy.length, true);
        mem().setUint8(retAddr + 4, 1);
      },
      "syscall/js.copyBytesToJS": (retAddr: number, dstRef: bigint, srcAddr: number, srcLen: number, _srcCap: number) => {
        const dst = unboxValue(dstRef);
        const src = loadSlice(srcAddr, srcLen);
        if (!(dst instanceof Uint8Array || dst instanceof Uint8ClampedArray)) {
          mem().setUint8(retAddr + 4, 0);
          return;
        }
        const toCopy = src.subarray(0, dst.length);
        dst.set(toCopy);
        mem().setUint32(retAddr, toCopy.length, true);
        mem().setUint8(retAddr + 4, 1);
      },
    };

    this.importObject = {
      wasi_snapshot_preview1: {
        fd_write: (fd: number, iovsPtr: number, iovsLen: number, nwrittenPtr: number) => {
          let nwritten = 0;
          if (fd === 1 || fd === 2) {
            for (let iovsI = 0; iovsI < iovsLen; iovsI++) {
              const iovPtr = iovsPtr + iovsI * 8;
              const ptr = mem().getUint32(iovPtr + 0, true);
              const len = mem().getUint32(iovPtr + 4, true);
              nwritten += len;
              for (let i = 0; i < len; i++) {
                const c = mem().getUint8(ptr + i);
                if (c === 13) {
                  continue;
                } else if (c === 10) {
                  const line = decoder.decode(new Uint8Array(logLine));
                  logLine = [];
                  console.log(line);
                } else {
                  logLine.push(c);
                }
              }
            }
          }
          mem().setUint32(nwrittenPtr, nwritten, true);
          return 0;
        },
        fd_read: () => wasiENOSYS,
        fd_close: () => wasiENOSYS,
        fd_fdstat_get: () => wasiENOSYS,
        fd_prestat_get: () => wasiEBADF,
        fd_prestat_dir_name: () => wasiENOSYS,
        fd_seek: () => wasiENOSYS,
        path_open: () => wasiENOSYS,
        proc_exit: (code: number) => {
          this.exited = true;
          this.exitCode = code;
          this._resolveExitPromise?.();
          throw tinygoWasmExit;
        },
        random_get: (bufPtr: number, bufLen: number) => {
          crypto.getRandomValues(loadSlice(bufPtr, bufLen));
          return 0;
        },
      },
      gojs,
      env: gojs,
    };
  }

  async run(instance: WebAssembly.Instance): Promise<void> {
    this._inst = instance;
    this._values = [NaN, 0, null, true, false, globalThis, this];
    this._goRefCounts = new Array<number>(this._values.length).fill(Infinity);
    this._ids = new Map<unknown, bigint>();
    this._idPool = [];
    this.exited = false;
    this.exitCode = 0;

    const exports = getExportsFromInstance(instance);
    if (exports._start) {
      const exitPromise = new Promise<void>((resolve) => {
        this._resolveExitPromise = resolve;
      });
      try {
        exports._start();
      } catch (e) {
        if (e !== tinygoWasmExit) throw e;
      }
      await exitPromise;
      return;
    }
    exports._initialize?.();
  }

  private _resume(): void {
    if (this.exited) {
      throw new Error("Go program has already exited");
    }
    const exports = getExportsFromInstance(this._inst);
    try {
      exports.resume();
    } catch (e) {
      if (e !== tinygoWasmExit) throw e;
    }
    if (this.exited) {
      this._resolveExitPromise?.();
    }
  }

  _makeFuncWrapper(id: number): (...args: unknown[]) => unknown {
    const go = this;
    return function (this: unknown) {
      const event: { id: number; this: unknown; args: IArguments; result?: unknown } = {
        id,
        this: this,
        args: arguments,
      };
      go._pendingEvent = event;
      go._resume();
      return event.result;
    };
  }
}

function getExportsFromInstance(instance: WebAssembly.Instance): TinyGoWasmExports {
  return instance.exports as unknown as TinyGoWasmExports;
}

export function createWasmHost(mod: WebAssembly.Module): WasmHost {
  const imports = WebAssembly.Module.imports(mod);
  for (const imp of imports) {
    if (imp.module === "wasi_snapshot_preview1") {
      return new TinyGo();
    }
  }
  return new Go();
}
