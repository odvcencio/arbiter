import assert from "node:assert/strict";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { createRuntime } from "../arbiter.ts";
import type { Delivery, ExpertFact, GovernedTraceResult, MatchedRule, WorkerInvocation } from "../arbiter.ts";

async function main(): Promise<void> {
  const tBoot0 = performance.now();
  const runtime = await createRuntime();
  const bootMs = performance.now() - tBoot0;

  // 1. Check (syntax error, dead-code warning, valid check)
  const badCheck = runtime.check(`rule Broken { when { ??? } }`);
  assert.equal(badCheck.ok, false);
  assert.ok(badCheck.error);

  const warnCheck = runtime.check(`
    rule NeverFires {
      when { false }
      then Nope {}
    }
    rule BigOrder {
      when { total >= 100 }
      then Flag { tier: "vip" }
    }
  `);
  assert.equal(warnCheck.ok, true);
  assert.equal(warnCheck.rules, 2);
  assert.ok((warnCheck.warnings?.length ?? 0) >= 1, "expected dead-code warning");

  // 2. Compile + governed eval + arbitrace + batch eval benchmark
  const info1 = runtime.compile(`
    tag "checkout"
    outcome CheckoutFlow {
      lane: string
    }
    rule BigOrder tags "checkout" {
      when { total >= 100 }
      then Flag { tier: "vip" }
    }
    flag new_checkout type boolean default false {
      when { country == "US" }
        then true
    }
    flag dark_mode type boolean default false {
      when { beta == true }
        then true
    }
    strategy checkout_flow returns CheckoutFlow {
      when { vip == true }
        then FastTrack { lane: "fast" }
      else Standard { lane: "std" }
    }
  `);
  assert.equal(info1.rules, 1);
  assert.equal(info1.flags, 2);
  assert.equal(info1.strategies, 1);

  const matched = runtime.evalGoverned({ total: 250 });
  assert.equal(matched.length, 1);
  assert.equal(matched[0].action, "Flag");
  assert.equal(matched[0].params.tier, "vip");

  const traced = runtime.evalGovernedWithTrace({ total: 250 }) as GovernedTraceResult;
  assert.equal(traced.matched.length, 1);
  assert.ok(traced.arbitrace.length > 0, "expected arbitrace steps");

  // Batch evaluation
  const batchCtxs = Array.from({ length: 1000 }, (_, i) => ({ total: i % 2 === 0 ? 150 : 10 }));
  const tBatch0 = performance.now();
  const batchRes = runtime.evalBatch<MatchedRule[]>(batchCtxs);
  const batchMs = performance.now() - tBatch0;
  assert.equal(batchRes.length, 1000);
  assert.equal(batchRes[0].length, 1);
  assert.equal(batchRes[1].length, 0);

  // Strategy evaluation
  const strat = runtime.evalStrategy("checkout_flow", { vip: true });
  assert.equal(strat.selected, "FastTrack");

  // 3. Multi-policy registry + binary wire bundle round-trip
  const bundled = runtime.compileBundle(`
    rule Discount {
      when { amount >= 50 }
      then Apply { pct: 10 }
    }
  `);
  assert.equal(bundled.rules, 1);
  runtime.loadBundle(bundled.bundle, "discounts");
  const discMatched = runtime.eval({ amount: 75 }, { bundleName: "discounts" });
  assert.equal(discMatched[0].action, "Apply");
  assert.equal(discMatched[0].params.pct, 10);

  const policies = runtime.listPolicies();
  assert.ok(policies.some((p) => p.name === "default"));
  assert.ok(policies.some((p) => p.name === "discounts"));
  assert.equal(runtime.deletePolicy("discounts"), true);

  // 4. Feature flags + allFlags + granular live runtime overrides
  const allFlagsBefore = runtime.allFlags({ country: "US", beta: true });
  assert.equal(allFlagsBefore.new_checkout.name, "true");
  assert.equal(allFlagsBefore.dark_mode.name, "true");

  runtime.setFlagOverride("default", "new_checkout", { KillSwitch: true });
  assert.equal(runtime.evalFlag("new_checkout", { country: "US" }).name, "false");
  const explanation = runtime.explainFlag("new_checkout", { country: "US" });
  assert.equal(explanation.reason, "kill-switched");

  runtime.setRuleOverride("default", "BigOrder", { KillSwitch: true });
  assert.equal(runtime.evalGoverned({ total: 250 }).length, 0);
  const ovSnap = runtime.getOverrides("default");
  assert.equal(ovSnap.rules?.BigOrder?.KillSwitch, true);
  assert.equal(ovSnap.flags?.new_checkout?.KillSwitch, true);
  runtime.applyOverrides({ bundle_id: "default", rules: {}, flags: {} });
  assert.equal(runtime.evalGoverned({ total: 250 }).length, 1);

  // 5. Atomic hot reload: invalid edit preserves last-known-good snapshot
  assert.throws(() => runtime.reload(`rule Broken { when { ??? } }`), /./);
  assert.equal(runtime.policyInfo().version, info1.version);

  const info2 = runtime.reload(`
    rule BigOrder {
      when { total >= 50 }
      then Flag { tier: "gold" }
    }
  `);
  assert.ok(info2.version > info1.version);
  assert.equal(runtime.evalGoverned({ total: 60 })[0].params.tier, "gold");

  // 6. Expert session syncFacts + sessionFacts
  runtime.compile(`
    expert rule HighTemp per_fact {
      when { any r in facts.Reading { r.temp >= 80 } }
      then emit Alert { sensor: r.key }
    }
  `);
  const sid = runtime.startSession({});
  const sync1 = runtime.syncFacts(sid, [
    { type: "Reading", key: "s1", fields: { temp: 90 } },
    { type: "Reading", key: "s2", fields: { temp: 40 } },
  ]);
  assert.equal(sync1.added, 2);
  assert.equal(runtime.sessionFacts(sid).length, 2);
  const sessRes = runtime.runSession(sid);
  assert.equal(sessRes.outcomes.length, 1);
  assert.equal(sessRes.outcomes[0].params.sensor, "s1");
  runtime.closeSession(sid);

  // 7. Async in-process source, worker, and sink capabilities + continuous workflow reload
  const enrichedDeliveries: Delivery[] = [];
  let thresholdSource = 90;

  runtime
    .registerSource("mem", async (target: string): Promise<ExpertFact[]> => {
      await new Promise((r) => setTimeout(r, 5));
      return [
        { type: "Lead", key: "lead-1", fields: { target, score: 95 } },
        { type: "Lead", key: "lead-2", fields: { target, score: 85 } },
      ];
    }, "in-memory async lead source")
    .registerWorker("webhook", async (inv: WorkerInvocation) => {
      await new Promise((r) => setTimeout(r, 5));
      return {
        Facts: [
          {
            type: inv.worker.Output,
            key: String(inv.delivery.outcome.params.key),
            fields: { enriched: true, min_score: thresholdSource },
          },
        ],
      };
    }, "async in-process enrichment worker")
    .registerSink("slack", async (delivery: Delivery) => {
      await new Promise((r) => setTimeout(r, 5));
      enrichedDeliveries.push(delivery);
    }, "async in-process notification sink");

  const wfSourceV1 = `
    outcome Qualified {
      key: string
    }

    outcome ReadyToNotify {
      key: string
    }

    fact EnrichedLead {
      enriched: bool
      min_score: number
    }

    worker enricher {
      input Qualified
      output EnrichedLead
      webhook https://local.internal/enrich
    }

    arbiter intake {
      poll 1s
      source mem://leads
      on Qualified worker enricher
    }

    arbiter notifier {
      poll 1s
      source worker://enricher
      on ReadyToNotify slack #ops
    }

    expert rule QualifyLead per_fact {
      when { any lead in facts.Lead { lead.score >= 90 } }
      then emit Qualified { key: lead.key }
    }

    expert rule EmitNotify per_fact {
      when { any e in facts.EnrichedLead { e.enriched == true } }
      then emit ReadyToNotify { key: e.key }
    }
  `;

  runtime.compileWorkflow(wfSourceV1);
  const caps = runtime.capabilities();
  assert.ok(caps.sources?.some((s) => s.scheme === "mem"));
  assert.ok(caps.sinks?.some((s) => s.kind === "slack"));
  assert.ok(caps.workers?.some((w) => w.kind === "webhook"));

  const tick1 = await runtime.tickWorkflow();
  assert.equal(tick1.workflow.arbiters.intake.outcomes.length, 1);
  const tick2 = await runtime.tickWorkflow();
  assert.equal(tick2.workflow.arbiters.notifier.outcomes.length, 1);
  assert.equal(enrichedDeliveries.length, 1);
  assert.equal(enrichedDeliveries[0].outcome.params.key, "lead-1");

  const srcStates = runtime.sourceStates();
  assert.equal(srcStates["mem://leads"].available, true);
  assert.equal(srcStates["mem://leads"].fact_count, 2);
  const snkStates = runtime.sinkStates();
  assert.ok(Object.keys(snkStates).length >= 2);
  assert.equal(runtime.ambiguousDeliveries().length, 0);

  // Hot-reload workflow rules mid-flight
  thresholdSource = 80;
  const wfSourceV2 = wfSourceV1.replace("lead.score >= 90", "lead.score >= 80");
  const reloadRes = runtime.reloadWorkflow(wfSourceV2);
  assert.equal(reloadRes.reloaded, true);

  await runtime.tickWorkflow();
  await runtime.tickWorkflow();
  assert.equal(enrichedDeliveries.length, 3);
  const deliveredKeys = enrichedDeliveries.map((d) => d.outcome.params.key);
  assert.ok(deliveredKeys.includes("lead-1"));
  assert.ok(deliveredKeys.includes("lead-2"));

  // 8. File-watching hot reload on disk
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), "arbiter-ts-watch-"));
  const policyFile = path.join(tmpDir, "policy.arb");
  try {
    await fs.writeFile(policyFile, `rule R { when { x == 1 } then Hit { v: 1 } }`);
    await runtime.loadFile(policyFile);
    assert.equal(runtime.evalGoverned({ x: 1 })[0].params.v, 1);

    let reloadedVersion = 0;
    const stopWatch = await runtime.watchFile(policyFile, {
      debounceMs: 20,
      onReload: (info) => {
        reloadedVersion = info.version;
      },
    });
    try {
      await fs.writeFile(policyFile, `rule R { when { x == 1 } then Hit { v: 2 } }`);
      for (let i = 0; i < 40 && reloadedVersion === 0; i++) {
        await new Promise((r) => setTimeout(r, 25));
      }
      assert.ok(reloadedVersion > 0, "expected watchFile to trigger hot reload");
      assert.equal(runtime.evalGoverned({ x: 1 })[0].params.v, 2);
    } finally {
      stopWatch();
    }
  } finally {
    await fs.rm(tmpDir, { recursive: true, force: true });
  }

  console.log(
    `ts wasm runtime ok (boot=${bootMs.toFixed(1)}ms, 1000-batch=${batchMs.toFixed(1)}ms, full product verified)`,
  );
  process.exit(0);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
