# Arbiter Language for VS Code

Full editor support for `.arb` files powered by `arbiter-lsp` (v1.0.0), with automatic fallback to `arbiter check` when `arbiter-lsp` is not on `PATH`:

- syntax highlighting, bracket pairing, folding, and `#` / `//` / `/* */` comments
- semantic highlighting (facts, outcomes, tables, member paths, module prefixes)
- diagnostics (including multi-file imported-module errors), hover docs, and completions
- go-to-definition, find references, whole-word rename, and document symbols
- canonical formatting (`format-on-save` enabled by default for `[arbiter]`) and code actions
- `Arbiter: Check Current File` command and starter snippets

## Local install

1. Install `vsce` if needed: `npm install -g @vscode/vsce`
2. Package the extension from this directory: `vsce package`
3. Install the generated `.vsix`: `code --install-extension arbiter-language-1.0.0.vsix`
4. Ensure `arbiter-lsp` (or `arbiter` CLI for CLI-only diagnostics) is on `PATH`, or configure `arbiter.lspPath` / `arbiter.cliPath` in VS Code settings (set `arbiter.lspPath` to `""` to force CLI-only checks).
