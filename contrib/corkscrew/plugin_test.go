package corkscrew_test

import (
	"context"
	"net"
	"strings"
	"testing"

	arbiter "m31labs.dev/arbiter"
	arbiterv1 "m31labs.dev/arbiter/api/arbiter/v1"
	"m31labs.dev/arbiter/capability"
	corkscrew "m31labs.dev/arbiter/contrib/corkscrew"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/expert/factsource"
	"m31labs.dev/arbiter/workflow"
	"m31labs.dev/corkscrewdb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func seedTestDB(t *testing.T, plugin *corkscrew.Plugin) {
	t.Helper()
	coll := plugin.Collection("precedents")
	entries := []struct {
		id   string
		text string
		meta map[string]string
	}{
		{
			id:   "case-phish",
			text: "credential harvesting fake login page stealing passkeys and session cookies",
			meta: map[string]string{"label": "phishing", "env": "prod", "service": "auth-edge"},
		},
		{
			id:   "case-billing",
			text: "invoice refund duplicate subscription charge card dispute",
			meta: map[string]string{"label": "billing", "env": "prod", "service": "billing-api"},
		},
		{
			id:   "case-staging",
			text: "credential harvesting staging synthetic drill test",
			meta: map[string]string{"label": "phishing", "env": "staging", "service": "auth-staging"},
		},
	}
	for _, item := range entries {
		if err := coll.Put(item.id, corkscrewdb.Entry{
			Text:     item.text,
			Metadata: item.meta,
		}); err != nil {
			t.Fatalf("Put %s: %v", item.id, err)
		}
	}
}

func TestInProcessCorkscrewWorkflowRecallWorkerAndSink(t *testing.T) {
	plugin, err := corkscrew.Open(t.TempDir())
	if err != nil {
		t.Fatalf("corkscrew.Open: %v", err)
	}
	defer plugin.Close()
	seedTestDB(t, plugin)

	src := []byte(`
fact RecallHit {
	label: string
	env: string
	service: string
	score: number
	rank: number
	collection: string
	version: number
	text: string
	trigger_key: string
}

fact Ticket {
	summary: string
}

outcome LookupRequest {
	key: string
	summary: string
}

outcome EscalateSecurity {
	key: string
	text: string
	severity: string
}

worker recall_precedents {
	input LookupRequest
	output RecallHit
	corkscrew "precedents?k=2&mode=hybrid&filter.env=prod"
}

arbiter triage {
	poll 1s
	source testfeed://tickets
	source worker://recall_precedents
	on LookupRequest worker recall_precedents
	on EscalateSecurity corkscrew "triage_memory"
}

expert rule RequestPrecedents priority 10 per_fact {
	when {
		any ticket in facts.Ticket { ticket.summary != "" }
	}
	then emit LookupRequest {
		key: ticket.key,
		summary: ticket.summary,
	}
}

expert rule EscalateMatchedPhishing priority 20 per_fact {
	when {
		any hit in facts.RecallHit {
			hit.label == "phishing"
			and hit.env == "prod"
		}
	}
	then emit EscalateSecurity {
		key: hit.trigger_key,
		text: "escalated phishing match " + hit.key,
		severity: "high",
	}
}
`)

	wf, err := workflow.Compile(src, workflow.Options{})
	if err != nil {
		t.Fatalf("workflow.Compile: %v", err)
	}

	opts, err := plugin.BindRunnerOptions(workflow.RunnerOptions{
		Loader: func(_ context.Context, target string) ([]expert.Fact, error) {
			if target != "testfeed://tickets" {
				t.Fatalf("unexpected loader target %q", target)
			}
			return []expert.Fact{{
				Type: "Ticket",
				Key:  "tkt-1",
				Fields: map[string]any{
					"summary": "fake login page stealing passkeys",
				},
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("BindRunnerOptions: %v", err)
	}

	runner, err := workflow.NewRunner(wf, opts)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	defer runner.Close()

	// Tick 1: evaluates ticket -> invokes CorkscrewDB worker -> populates worker://recall_precedents.
	first, err := runner.Tick(context.Background())
	if err != nil {
		t.Fatalf("first Tick: %v", err)
	}
	workerSnap := first.Sources["worker://recall_precedents"]
	if !workerSnap.Available || workerSnap.FactCount == 0 {
		t.Fatalf("expected non-empty worker recall hits, got %+v", workerSnap)
	}

	// Tick 2: evaluates RecallHit -> emits EscalateSecurity -> persists to CorkscrewDB "triage_memory".
	second, err := runner.Tick(context.Background())
	if err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	var escalated bool
	for _, out := range second.Workflow.Arbiters["triage"].Delta.Outcomes {
		if out.Name == "EscalateSecurity" && out.Params["key"] == "tkt-1" {
			escalated = true
		}
	}
	if !escalated {
		t.Fatalf("expected EscalateSecurity outcome in tick 2, got %+v", second.Workflow.Arbiters["triage"].Delta.Outcomes)
	}

	// Verify EscalateSecurity was indexed in-process into "triage_memory" via CorkscrewDB default Omni-563K embedder.
	memoryHits, err := plugin.LoadSource(context.Background(), "corkscrew://triage_memory?q=escalated%20phishing&k=2&filter.severity=high")
	if err != nil {
		t.Fatalf("LoadSource triage_memory: %v", err)
	}
	if len(memoryHits) == 0 || memoryHits[0].Key != "tkt-1" {
		t.Fatalf("expected persisted EscalateSecurity memory for tkt-1, got %+v", memoryHits)
	}
}

func TestGRPCAndInProcessCapabilityParity(t *testing.T) {
	plugin, err := corkscrew.Open(t.TempDir())
	if err != nil {
		t.Fatalf("corkscrew.Open: %v", err)
	}
	defer plugin.Close()
	seedTestDB(t, plugin)

	lis := bufconn.Listen(1 << 20)
	grpcSrv := grpc.NewServer()
	corkscrew.RegisterGRPC(grpcSrv, plugin)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	adapter := capability.NewGRPCAdapter(arbiterv1.NewCapabilityServiceClient(conn))
	opts, manifest, err := adapter.BindRunnerOptions(context.Background(), workflow.RunnerOptions{})
	if err != nil {
		t.Fatalf("adapter.BindRunnerOptions: %v", err)
	}
	if _, ok := manifest.Sources[corkscrew.Scheme]; !ok {
		t.Fatalf("expected corkscrew source capability in manifest: %+v", manifest)
	}
	if _, ok := manifest.Sinks[corkscrew.HandlerKind]; !ok {
		t.Fatalf("expected corkscrew sink capability in manifest: %+v", manifest)
	}
	if _, ok := manifest.Workers[corkscrew.HandlerKind]; !ok {
		t.Fatalf("expected corkscrew worker capability in manifest: %+v", manifest)
	}

	src := []byte(`
fact Precedent {
	label: string
	env: string
	service: string
	score: number
	rank: number
	collection: string
	version: number
	text: string
}

outcome StoredAlert {
	key: string
	text: string
}

arbiter remote_triage {
	poll 1s
	source "corkscrew://precedents?q=duplicate%20invoice%20refund&k=1&type=Precedent&mode=dense"
	on StoredAlert corkscrew "remote_memory"
}

expert rule FlagBilling priority 10 per_fact {
	when {
		any p in facts.Precedent { p.label == "billing" }
	}
	then emit StoredAlert {
		key: p.key,
		text: "billing dispute precedent observed",
	}
}
`)
	wf, err := workflow.Compile(src, workflow.Options{})
	if err != nil {
		t.Fatalf("workflow.Compile: %v", err)
	}
	runner, err := workflow.NewRunner(wf, opts)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	defer runner.Close()

	res, err := runner.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	outcomes := res.Workflow.Arbiters["remote_triage"].Delta.Outcomes
	if len(outcomes) != 1 || outcomes[0].Name != "StoredAlert" || outcomes[0].Params["key"] != "case-billing" {
		t.Fatalf("unexpected remote triage outcomes: %+v", outcomes)
	}

	stored, err := plugin.LoadSource(context.Background(), "corkscrew://remote_memory?q=dispute%20precedent&k=1")
	if err != nil {
		t.Fatalf("LoadSource remote_memory: %v", err)
	}
	if len(stored) != 1 || stored[0].Key != "case-billing" {
		t.Fatalf("expected remote sink write-back for case-billing, got %+v", stored)
	}
}

func TestBindRunnerOptionsConflictIsAtomicAndValidatesTargets(t *testing.T) {
	plugin, err := corkscrew.Open(t.TempDir())
	if err != nil {
		t.Fatalf("corkscrew.Open: %v", err)
	}
	defer plugin.Close()
	seedTestDB(t, plugin)

	existingSources := map[string]workflow.SourceCapabilitySpec{}
	existingHandlers := map[arbiter.ArbiterHandlerKind]workflow.OutcomeHandler{
		corkscrew.HandlerKind: workflow.OutcomeHandlerFunc(func(context.Context, workflow.Delivery) error { return nil }),
	}
	if _, err := plugin.BindRunnerOptions(workflow.RunnerOptions{
		SourceCapabilities: existingSources,
		Handlers:           existingHandlers,
	}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("expected handler conflict error, got: %v", err)
	}
	if len(existingSources) != 0 {
		t.Fatalf("caller SourceCapabilities mutated on error: %+v", existingSources)
	}

	// Verify prefix.*, bm25 mode, min_score filtering, and invalid targets.
	prefixHits, err := plugin.LoadSource(context.Background(), "corkscrew://precedents?q=passkeys&mode=bm25&prefix.service=auth-")
	if err != nil || len(prefixHits) == 0 {
		t.Fatalf("expected bm25 + prefix.service hits, got hits=%+v err=%v", prefixHits, err)
	}
	noneHits, err := plugin.LoadSource(context.Background(), "corkscrew://precedents?q=passkeys&min_score=999")
	if err != nil || len(noneHits) != 0 {
		t.Fatalf("expected high min_score to filter all hits cleanly, got hits=%+v err=%v", noneHits, err)
	}
	if _, err := plugin.LoadSource(context.Background(), "corkscrew://precedents"); err == nil {
		t.Fatal("expected missing ?q error")
	}
	if _, err := plugin.LoadSource(context.Background(), "corkscrew://precedents?q=ok&mode=invalid"); err == nil {
		t.Fatal("expected invalid mode error")
	}
	if _, err := plugin.LoadSource(context.Background(), "corkscrew://"); err == nil {
		t.Fatal("expected missing collection name error")
	}

	// Verify factsource registration works globally.
	if err := plugin.RegisterFactSource(); err != nil {
		t.Fatalf("RegisterFactSource: %v", err)
	}
	loaded, err := factsource.Load("corkscrew://precedents?q=invoice&k=1")
	if err != nil || len(loaded) == 0 || loaded[0].Key != "case-billing" {
		t.Fatalf("factsource.Load corkscrew:// failed: loaded=%+v err=%v", loaded, err)
	}
}
