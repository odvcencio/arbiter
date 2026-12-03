const assert = require("node:assert/strict");
const { status } = require("@grpc/grpc-js");
const { ArbiterClient } = require("../src");

const source = `
rule Approve {
  when { user.score >= 700 and none item in user.items { true } }
  then Approved { tier: "gold" }
}
`;

async function main() {
  const client = new ArbiterClient(`http://127.0.0.1:${process.env.ARBITER_SDK_SMOKE_PORT || "18081"}`);
  try {
    const publish = await client.publishBundle({ name: "node-smoke", source });
    const result = await client.evaluateRules({
      bundleName: "node-smoke",
      context: { user: { score: 720, items: [] } },
      requestId: "node-smoke",
    });
    if (!result.matched || result.matched.length !== 1 || result.matched[0].action !== "Approved") {
      throw new Error(`unexpected evaluate response: ${JSON.stringify(result)}`);
    }
    const bundle = await client.getBundle({ bundleId: publish.bundleId });
    assert.ok(bundle.rulesArtifact.length > 0 && bundle.bundle.rulesArtifactSha256.length === 64);
    // Model a lost reply after the server accepted a rollback.
    let rollbackCalls = 0;
    client.client.RollbackBundle = (_request, _metadata, reply) => {
      rollbackCalls++;
      reply({ code: status.UNAVAILABLE });
    };
    await assert.rejects(client.rollbackBundle({ name: "node-smoke" }), error => error.code === status.UNAVAILABLE);
    assert.equal(rollbackCalls, 1);
    console.log(`node sdk ok: ${publish.bundleId}`);
  } finally {
    client.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
