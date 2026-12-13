import assert from "node:assert/strict";
import fs from "node:fs/promises";
import { before, test } from "node:test";
import { createRuntime, defaultWasmPath } from "./arbiter.ts";
import type { ArbiterRuntime } from "./arbiter.ts";

let runtime: ArbiterRuntime;

before(async () => {
  runtime = await createRuntime();
});

test("defaultWasmPath resolves to an existing arbiter.wasm file", async () => {
  const wasmPath = defaultWasmPath();
  assert.ok(wasmPath.endsWith("arbiter.wasm"), `unexpected wasm path: ${wasmPath}`);
  const stat = await fs.stat(wasmPath);
  assert.ok(stat.isFile(), "expected defaultWasmPath() to point to a file");
  assert.ok(stat.size > 0, "expected arbiter.wasm to be non-empty");
});

test("compiles and evaluates rules, strategies, flags, and expert sessions end-to-end", () => {
  const info = runtime.compile(`
    tag "checkout"

    outcome CheckoutFlow {
      lane: string
    }

    fact Reading {
      temp: number
    }

    fact Overheat {
      sensor: string
    }

    outcome Alert {
      sensor: string
    }

    rule BigOrder tags "checkout" {
      when { total >= 100 }
      then Flag { tier: "vip" }
    }

    flag new_checkout type boolean default false {
      when { country == "US" }
        then true
    }

    strategy checkout_flow returns CheckoutFlow {
      when { vip == true }
        then FastTrack { lane: "fast" }
      else Standard { lane: "std" }
    }

    expert rule DeriveOverheat per_fact {
      when {
        any r in facts.Reading { r.temp >= 80 }
      }
      then assert Overheat {
        key: r.key,
        sensor: r.key,
      }
    }

    expert rule HighTemp per_fact {
      when {
        any o in facts.Overheat { o.sensor != "" }
      }
      then emit Alert {
        sensor: o.sensor,
      }
    }
  `);

  assert.equal(info.loaded, true);
  assert.equal(info.rules, 1);
  assert.equal(info.flags, 1);
  assert.equal(info.strategies, 1);

  const matched = runtime.eval({ total: 150 });
  assert.equal(matched.length, 1);
  assert.equal(matched[0].action, "Flag");
  assert.equal(matched[0].params.tier, "vip");

  const governed = runtime.evalGoverned({ total: 150 });
  assert.equal(governed.length, 1);
  assert.equal(governed[0].name, "BigOrder");

  const fastStrat = runtime.evalStrategy("checkout_flow", { vip: true });
  assert.equal(fastStrat.selected, "FastTrack");
  assert.equal(fastStrat.params?.lane, "fast");

  const stdStrat = runtime.evalStrategy("checkout_flow", { vip: false });
  assert.equal(stdStrat.selected, "Standard");
  assert.equal(stdStrat.params?.lane, "std");

  const usFlag = runtime.evalFlag("new_checkout", { country: "US" });
  assert.equal(usFlag.name, "true");
  const caFlag = runtime.evalFlag("new_checkout", { country: "CA" });
  assert.equal(caFlag.name, "false");
  const flagExp = runtime.explainFlag("new_checkout", { country: "US" });
  assert.equal(flagExp.variant.name, "true");
  const allFlags = runtime.allFlags({ country: "US" });
  assert.equal(allFlags.new_checkout.name, "true");

  const sid = runtime.startSession({});
  try {
    runtime.assertFact(sid, { type: "Reading", key: "s1", fields: { temp: 92 } });
    runtime.assertFact(sid, { type: "Reading", key: "s2", fields: { temp: 50 } });
    assert.equal(runtime.sessionFacts(sid).length, 2);

    const res1 = runtime.runSession(sid);
    assert.equal(res1.outcomes.length, 1);
    assert.equal(res1.outcomes[0].name, "Alert");
    assert.equal(res1.outcomes[0].params.sensor, "s1");
    assert.ok(
      res1.facts.some((f) => f.type === "Overheat" && f.key === "s1"),
      "expected derived Overheat fact for s1",
    );

    // Retracting s1 retracts the derived Overheat fact via truth maintenance.
    runtime.retractFact(sid, "Reading", "s1");
    const res2 = runtime.runSession(sid);
    assert.equal(
      res2.facts.some((f) => f.type === "Overheat" && f.key === "s1"),
      false,
      "expected derived Overheat fact to be retracted after retracting s1",
    );
    assert.equal(runtime.sessionFacts(sid).length, 1);
  } finally {
    runtime.closeSession(sid);
  }
});

test("invalid flag and expert rule blocks surface errors on check() and compile()", () => {
  const invalidFlag = `
    flag broken_flag type multivariate default "control" {
      variant "control" {
        limit: 10,
      }
      when { country == "US" }
        then "undeclared_variant"
    }
  `;
  const flagCheck = runtime.check(invalidFlag);
  assert.equal(flagCheck.ok, false);
  assert.ok(flagCheck.error && flagCheck.error.length > 0);
  assert.throws(() => runtime.compile(invalidFlag), /./);

  const invalidExpertRule = `
    fact Reading {
      temp: number
    }
    outcome Alert {
      sensor: string
    }
    expert rule BadPerFact per_fact {
      when {
        any r in facts.Reading { r.temp >= 80 }
      }
      for 5m
      then emit Alert {
        sensor: r.key,
      }
    }
  `;
  const expertCheck = runtime.check(invalidExpertRule);
  assert.equal(expertCheck.ok, false);
  assert.ok(expertCheck.error && expertCheck.error.length > 0);
  assert.throws(() => runtime.compile(invalidExpertRule), /./);
});

test("reload() rolls back atomically to prior working default policy when workflow reload fails", () => {
  const v1Source = `
    rule Baseline {
      when { amount >= 100 }
      then Allow { tier: "v1" }
    }
  `;
  const v1Info = runtime.compile(v1Source);
  assert.equal(runtime.evalGoverned({ amount: 150 })[0].params.tier, "v1");

  // This source compiles as stateless/expert rules, but contains an arbiter block
  // that fails workflow compilation/runner setup (unregistered source/sink).
  const badWorkflowPolicy = `
    rule CandidateV2 {
      when { amount >= 10 }
      then Allow { tier: "v2" }
    }

    outcome Alert {
      msg: string
    }

    expert rule EmitAlert {
      when { input.trigger == true }
      then emit Alert { msg: "boom" }
    }

    arbiter broken_wf {
      poll 1s
      source unregistered_scheme://events
      on Alert unregistered_sink #ops
    }
  `;

  assert.throws(() => runtime.reload(badWorkflowPolicy), /./);

  // Default policy must still be v1 (rolled back atomically), not CandidateV2.
  const afterInfo = runtime.policyInfo();
  assert.equal(afterInfo.checksum, v1Info.checksum);
  const matched = runtime.evalGoverned({ amount: 150 });
  assert.equal(matched.length, 1);
  assert.equal(matched[0].name, "Baseline");
  assert.equal(matched[0].params.tier, "v1");
  assert.equal(runtime.evalGoverned({ amount: 20 }).length, 0);
});
