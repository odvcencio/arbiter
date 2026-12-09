import * as cp from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import * as vscode from "vscode";

const diagnosticPattern = /^(.*?):(\d+)(?::(\d+))?:\s+(.*)$/;

interface LanguageClientHandle {
  start(): void;
  stop(): Promise<void> | void;
  dispose?(): void;
}

let lspClient: LanguageClientHandle | null = null;

function tryStartLSP(context: vscode.ExtensionContext): boolean {
  const lspPath = vscode.workspace.getConfiguration("arbiter").get<string>("lspPath", "arbiter-lsp");
  if (!lspPath) return false;

  try {
    cp.execFileSync(lspPath, ["--help"], { timeout: 2000, stdio: "ignore" });
  } catch {
    try {
      fs.accessSync(lspPath, fs.constants.X_OK);
    } catch {
      return false;
    }
  }

  const serverOptions = {
    command: lspPath,
    args: [] as string[],
    options: {},
  };
  const clientOptions = {
    documentSelector: [{ scheme: "file", language: "arbiter" }],
  };

  try {
    // vscode-languageclient may not be bundled — gracefully degrade.
    // eslint-disable-next-line @typescript-eslint/no-require-imports
    const { LanguageClient } = require("vscode-languageclient/node") as {
      LanguageClient: new (
        id: string,
        name: string,
        serverOptions: unknown,
        clientOptions: unknown,
      ) => LanguageClientHandle;
    };
    const client = new LanguageClient("arbiter-lsp", "Arbiter Language Server", serverOptions, clientOptions);
    lspClient = client;
    client.start();
    context.subscriptions.push(client as unknown as vscode.Disposable);
    return true;
  } catch {
    return false;
  }
}

export function activate(context: vscode.ExtensionContext): void {
  const lspActive = tryStartLSP(context);
  if (lspActive) {
    context.subscriptions.push(
      vscode.commands.registerCommand("arbiter.checkCurrentFile", () => {
        const editor = vscode.window.activeTextEditor;
        if (editor && isArbiterDocument(editor.document)) {
          void editor.document.save();
        }
      }),
    );
    return;
  }

  const collection = vscode.languages.createDiagnosticCollection("arbiter");
  const ownedDiagnostics = new Map<string, string[]>();
  let warnedMissingCLI = false;

  context.subscriptions.push(collection);

  const runCheck = async (document: vscode.TextDocument, manual: boolean): Promise<void> => {
    if (!isArbiterDocument(document) || document.isUntitled) {
      return;
    }

    const rootKey = document.uri.toString();
    clearOwnedDiagnostics(collection, ownedDiagnostics, rootKey);

    const cliPath = vscode.workspace.getConfiguration("arbiter", document.uri).get<string>("cliPath", "arbiter");
    const cwd = workspaceDir(document.uri);

    let output: string;
    try {
      output = await execFile(cliPath, ["check", document.uri.fsPath], cwd);
    } catch (err) {
      const e = err as NodeJS.ErrnoException & { stdout?: string; stderr?: string };
      if (e && e.code === "ENOENT") {
        if (!warnedMissingCLI) {
          warnedMissingCLI = true;
          void vscode.window.showWarningMessage(
            "Arbiter CLI not found in PATH. Set arbiter.cliPath to enable diagnostics.",
          );
        }
        return;
      }
      output = `${e?.stdout ?? ""}\n${e?.stderr ?? ""}`.trim();
      if (!output) {
        output = String(e?.message ?? err);
      }
    }

    const { grouped, hasDiagnostics } = parseDiagnostics(output, document.uri);
    const touched: string[] = [];
    for (const [key, diagnostics] of grouped.entries()) {
      const uri = vscode.Uri.parse(key);
      collection.set(uri, diagnostics);
      touched.push(key);
    }
    ownedDiagnostics.set(rootKey, touched);

    if (manual && !hasDiagnostics) {
      void vscode.window.showInformationMessage(`Arbiter check passed: ${path.basename(document.uri.fsPath)}`);
    }
  };

  context.subscriptions.push(
    vscode.commands.registerCommand("arbiter.checkCurrentFile", async () => {
      const document = vscode.window.activeTextEditor?.document;
      if (!document || !isArbiterDocument(document)) {
        return;
      }
      await runCheck(document, true);
    }),
  );

  context.subscriptions.push(
    vscode.workspace.onDidOpenTextDocument((document) => {
      if (shouldAutoCheck(document)) {
        void runCheck(document, false);
      }
    }),
  );

  context.subscriptions.push(
    vscode.workspace.onDidSaveTextDocument((document) => {
      if (shouldAutoCheck(document)) {
        void runCheck(document, false);
      }
    }),
  );

  context.subscriptions.push(
    vscode.workspace.onDidCloseTextDocument((document) => {
      if (!isArbiterDocument(document)) {
        return;
      }
      clearOwnedDiagnostics(collection, ownedDiagnostics, document.uri.toString());
    }),
  );

  const active = vscode.window.activeTextEditor?.document;
  if (active && shouldAutoCheck(active)) {
    void runCheck(active, false);
  }
}

export function deactivate(): Promise<void> | void {
  if (lspClient) {
    return lspClient.stop();
  }
}

function shouldAutoCheck(document: vscode.TextDocument): boolean {
  if (!isArbiterDocument(document)) {
    return false;
  }
  return vscode.workspace.getConfiguration("arbiter", document.uri).get<boolean>("runCheckOnSave", true);
}

function isArbiterDocument(document: vscode.TextDocument): boolean {
  return !!document && document.languageId === "arbiter" && document.uri.scheme === "file";
}

function workspaceDir(uri: vscode.Uri): string {
  const folder = vscode.workspace.getWorkspaceFolder(uri);
  if (folder) {
    return folder.uri.fsPath;
  }
  return path.dirname(uri.fsPath);
}

function clearOwnedDiagnostics(
  collection: vscode.DiagnosticCollection,
  ownedDiagnostics: Map<string, string[]>,
  rootKey: string,
): void {
  const previous = ownedDiagnostics.get(rootKey);
  if (!previous) {
    return;
  }
  for (const uriKey of previous) {
    collection.delete(vscode.Uri.parse(uriKey));
  }
  ownedDiagnostics.delete(rootKey);
}

function execFile(command: string, args: string[], cwd: string): Promise<string> {
  return new Promise((resolve, reject) => {
    cp.execFile(command, args, { cwd }, (error, stdout, stderr) => {
      const output = `${stdout || ""}\n${stderr || ""}`.trim();
      if (error) {
        const enriched = error as cp.ExecFileException & { stdout?: string; stderr?: string };
        enriched.stdout = stdout;
        enriched.stderr = stderr;
        reject(enriched);
        return;
      }
      resolve(output);
    });
  });
}

function parseDiagnostics(
  output: string,
  fallbackURI: vscode.Uri,
): { grouped: Map<string, vscode.Diagnostic[]>; hasDiagnostics: boolean } {
  const grouped = new Map<string, vscode.Diagnostic[]>();
  let hasDiagnostics = false;
  const lines = String(output || "")
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);

  for (const line of lines) {
    if (line.endsWith(": ok")) {
      continue;
    }
    const match = line.match(diagnosticPattern);
    if (!match) {
      appendDiagnostic(grouped, fallbackURI, 0, 0, line);
      hasDiagnostics = true;
      continue;
    }

    const file = match[1];
    const lineNumber = Math.max(parseInt(match[2], 10), 1);
    const column = match[3] ? Math.max(parseInt(match[3], 10), 1) : 1;
    appendDiagnostic(grouped, vscode.Uri.file(file), lineNumber - 1, column - 1, match[4]);
    hasDiagnostics = true;
  }

  return { grouped, hasDiagnostics };
}

function appendDiagnostic(
  grouped: Map<string, vscode.Diagnostic[]>,
  uri: vscode.Uri,
  line: number,
  column: number,
  message: string,
): void {
  const key = uri.toString();
  const diagnostics = grouped.get(key) || [];
  const start = new vscode.Position(line, Math.max(column, 0));
  const end = new vscode.Position(line, Math.max(column, 0) + 1);
  diagnostics.push(new vscode.Diagnostic(new vscode.Range(start, end), message, vscode.DiagnosticSeverity.Error));
  grouped.set(key, diagnostics);
}
