# Check policy behavior before an upgrade

Compare the current and candidate compiled rules against the same inputs before
changing a policy, compiler, or grammar. Retain the current artifact while its
decisions can still be audited.

## Export and compare

Run the first command with the compiler that built the deployed policy. Run
the second with the candidate compiler.

```sh
arbiter compile rules.arb --rules-artifact deployed.arbrules
arbiter compile rules.arb --rules-artifact candidate.arbrules
arbiter diff deployed.arbrules candidate.arbrules \
  --audit decisions.jsonl --json --fail-on-change
```

Use `--data-file contexts.json --key request_id` in place of `--audit` for a
curated JSON fixture. Each object can include an RFC 3339 `__now` value for
time-sensitive rules. With an audit log, both evaluations use the recorded
facts, clock, and override snapshot when available. The JSON report includes
the arbitrace from both artifacts for each changed decision. Review intentional
changes with the policy owner before activation.

### Upgrade from a release without rules artifacts

If the deployed release predates `--rules-artifact`, keep its audit log and
run `arbiter replay candidate.arbrules --audit decisions.jsonl --json` with the
new CLI before restarting the server. This compares the candidate with the
recorded results. The report identifies entries whose artifact or override
snapshot could not be verified. Your first restart with artifact support pins
the rules compiled by that build.

## Reproduce an audited rule decision

```sh
arbiter replay deployed.arbrules --audit decisions.jsonl \
  --request-id req-42 --require-exact --json
```

Exact replay requires a matching compiled artifact digest, a recorded override
snapshot and evaluation time, and the same rule results. Old audit entries can
still be compared, but their artifact or override state can be unverified.
Filter mixed-bundle audit logs so the entries refer to the same artifact.

A rules artifact contains rule and segment bytecode, including governance
metadata and readable names. The hosted registry persists it and agents sync
it with the bundle. Flags, strategies, and expert programs load from source.
Run their policy tests with both compiler versions when qualifying a release.
