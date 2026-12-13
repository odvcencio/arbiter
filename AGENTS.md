# Arbiter

Arbiter is a compact language for governed outcomes. This repository holds the Go compiler, the bytecode VM, the CLI and the runtimes. It compiles `.arb` files to bytecode and evaluates them in four modes: stateless rules, feature flags, expert inference (forward chaining) and continuous arbiters (always-on workflows). Module path: `m31labs.dev/arbiter`.

If you are helping someone use Arbiter as a dependency rather than change it, read the [using-arbiter skill](https://github.com/odvcencio/m31labs-skills/blob/main/skills/using-arbiter/SKILL.md) instead.

## Build and test

These are the commands CI runs (`.github/workflows/ci.yml`):

```bash
go test ./... -count=1 -short -timeout=120s      # full suite
go vet ./...
go run ./cmd/arbiter check testdata/fraud.arb    # validate a rule file
go build -tags grammar_blobs_external ./cmd/arbiter
```

- CI also builds `./cmd/arbiter-agent`, `./cmd/arbiter-runtime`, `./cmd/arbiter-lsp` and, with `GOOS=js GOARCH=wasm`, `./cmd/arbiter-wasm`, all with `-tags grammar_blobs_external`. `deploy/Dockerfile` uses the same tag.
- `make generate` regenerates `grammar/grammar.bin` (the embedded parse table) and `grammar/grammar.json` after a grammar change.
- `make proto` regenerates `api/arbiter/v1/*.pb.go` from `proto/arbiter/v1/*.proto`. It needs `protoc`, `protoc-gen-go` and `protoc-gen-go-grpc` on `PATH`.

## Determinism

The game AI runtime (`gameai/`) must give the same decisions on every target.

- `scripts/check-no-fma.sh` (`make fma-check`) fails if the arm64 build fuses a multiply and an add in Arbiter code. CI runs it on every pull request.
- `make parity` runs the cross-target check (amd64 v1 and v3, js/wasm, arm64). Set `PARITY_ARM64_HOST` to a native arm64 macOS SSH host first. The `parity` workflow runs the same matrix in CI.

## Releases and deploy

- A `v*` tag runs `.github/workflows/release.yml` (GoReleaser).
- `deploy/Dockerfile` builds an Alpine image. Its default command is `arbiter serve --grpc 0.0.0.0:8081 --data-dir /var/lib/arbiter`.
- `deploy/k8s.yaml` ships the image as `replace-with-your-registry/arbiter:latest`; set your own registry before you apply it.
- Deploy with `kubectl`, not Docker Compose or Helm.

## Key directories

| Path | Purpose |
|------|---------|
| `compiler/` | Bytecode compiler pipeline |
| `vm/` | Virtual machine execution |
| `bytecode/` | Opcodes and compiled ruleset types shared by compiler, VM and bundle codec (no parser) |
| `gameai/` | Parser-free game AI runtime: bundles as CPU decisions, deterministic on every target |
| `ir/` | Intermediate representation |
| `expert/` | Forward-chaining expert inference |
| `workflow/` | Continuous arbiter runtime |
| `govern/` | Kill switches, rollouts, prerequisites |
| `strategy/` | Strategy declaration evaluation |
| `flags/` | Feature flag resolution |
| `dataplane/` | Data plane and fact sources |
| `cmd/arbiter/` | CLI (check, compile, eval, diff, replay, serve, and more) |
| `sdks/` | TypeScript (in-process WASM), Python, Rust client SDKs |
| `examples/` | Example `.arb` files |

## Commits and prose (M31 Labs agents)

- Commit with `buckley commit --yes --minimal-output`, not `git commit`. It pushes the branch by default. Do not add Co-Authored-By lines, and do not pass `--skip-entities`.
- Specs, plans and design documents live in `hypha://m31labs/arbiter`, not in this repository.
- Prose follows decision 0012 and the `writing-plainly` skill in `hypha://m31labs/hyphae`.
