# Arbiter Agent Instructions

## What This Is

Arbiter is a compact language for governed outcomes. The compiler (this repo) is written in Go. It compiles `.arb` files to bytecode and evaluates them via a VM. Four evaluation modes: stateless eval, feature flags, expert inference (forward-chaining), and continuous arbiters (always-on workflows). Module path: `m31labs.dev/arbiter`.

For agents helping someone use Arbiter as a dependency, read the canonical skill first: [using-arbiter](https://github.com/odvcencio/m31labs-skills/blob/main/skills/using-arbiter/SKILL.md).

## Build & Test

```bash
go test ./... -count=1 -short -timeout=120s   # run tests
go vet ./...                                    # lint
go build ./cmd/arbiter                          # build CLI
go build ./cmd/arbiter-agent                    # build agent
go run ./cmd/arbiter check testdata/fraud.arb   # validate a rule file
```

## Commits

- Use `buckley commit --yes -min -graft` — not `git commit`.
- No Co-Authored-By lines.
- Never commit spec docs, plans, or design documents.
- Entity extraction always on (never `--skip-entities`).

## Agent Coordination

- Register with a tree species name: `graft workon --as "{name}"` (birch, cedar, maple, oak, etc.)
- Run `graft coord check` before committing.
- Sign off when done: `graft workon --done --as "{name}"`

## Deploy

- Dockerfile: `deploy/Dockerfile` — multi-stage Alpine build, entry point `arbiter serve --grpc :8081`
- K8s manifests: `deploy/k8s.yaml` — the image ships as `replace-with-your-registry/arbiter:latest`; set it to your own registry before applying
- Use `kubectl`, not docker compose or Helm.

## Key Directories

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
| `cmd/arbiter/` | CLI (check, compile, eval, diff, replay, serve, etc.) |
| `sdks/` | TypeScript (in-process WASM), Python, Rust client SDKs |
| `examples/` | Example `.arb` files |

## Prose: Plain language

Write plainly: lead with the point, use common words and the active voice, keep each term consistent, back claims with evidence (numbers, links, test output), and say what you did not verify. M31 agents: see decision 0012 and the `writing-plainly` skill in hypha://m31labs/hyphae.
