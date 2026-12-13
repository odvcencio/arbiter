# `contrib/corkscrew` — Embedded CorkscrewDB Capability Module

`m31labs.dev/arbiter/contrib/corkscrew` is a nested Go module connecting Arbiter workflows directly to **CorkscrewDB** (`m31labs.dev/corkscrewdb`) and its bundled pure-Go **Omni-563K** default embedder (`corkscrewdb-omni-563k-embedder`) with zero external services, Python runtimes, or root module cycles.

## In-Process Usage

```go
package main

import (
	"context"
	"log"

	corkscrew "m31labs.dev/arbiter/contrib/corkscrew"
	"m31labs.dev/arbiter/workflow"
)

func main() {
	plugin, err := corkscrew.Open("./corkscrew.csdb")
	if err != nil {
		log.Fatal(err)
	}
	defer plugin.Close()

	wf, err := workflow.CompileFile("triage.arb", workflow.Options{})
	if err != nil {
		log.Fatal(err)
	}

	opts, err := plugin.BindRunnerOptions(workflow.RunnerOptions{})
	if err != nil {
		log.Fatal(err)
	}

	runner, err := workflow.NewRunner(wf, opts)
	if err != nil {
		log.Fatal(err)
	}
	defer runner.Close()

	if _, err := runner.Tick(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

## URI Format

- **Source (`corkscrew://<collection>?q=...`)**:
  - `q`: search query string (required for sources)
  - `k`: max results (default `5`)
  - `mode`: `hybrid` (default, dense + BM25F RRF fusion), `dense`, or `bm25`
  - `type`: emitted `Fact.Type` (default `RecallHit`)
  - `min_score`: minimum float64 similarity/fused score filter
  - `filter.<key>=<value>`: exact metadata filter
  - `prefix.<key>=<value>`: metadata prefix filter
- **Sink (`on Outcome corkscrew "<collection>"`)**:
  - Optional query params: `?text_field=...&key_field=...`
- **Worker (`worker recall { ... corkscrew "<collection>?k=3" }`)**:
  - `action=search` (default) searches by outcome query parameters (`text_field`, `query`, `text`, `summary`, `description`, `message`, `body`, or fallback `q`) and emits facts/outcomes.
  - `action=put` indexes the outcome into CorkscrewDB and returns confirmation.
- **Emitted search fact fields**:
  - `key` (`Fact.Key`), `text`, `score`, `rank`, `collection`, `version`, all string entry metadata fields, and `trigger_key` (for worker facts when incoming outcome has `key`/`id`).

## Standalone Remote Capability Server

```bash
go run ./cmd/arbiter-corkscrew --data ./corkscrew.csdb --grpc 127.0.0.1:7090
```

Then point `arbiter-runtime --capability-grpc 127.0.0.1:7090` (with `--auth-token` / TLS flags in production) at the running process.
