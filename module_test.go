package arbiter

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"m31labs.dev/arbiter/vm"
)

func TestFindManifest(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "fraud", "scoring")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifestPath := filepath.Join(dir, "arbiter.toml")
	if err := os.WriteFile(manifestPath, []byte(`[project]
name = "myproject"
version = "1.0.0"
`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Call findManifest from a file inside the subdirectory.
	filePath := filepath.Join(subDir, "scoring.arb")
	manifest, err := findManifest(filePath)
	if err != nil {
		t.Fatalf("findManifest: %v", err)
	}
	if manifest == nil {
		t.Fatal("findManifest = nil, want manifest")
	}
	if manifest.Project.Name != "myproject" {
		t.Fatalf("manifest.Project.Name = %q, want %q", manifest.Project.Name, "myproject")
	}
	if manifest.Project.Version != "1.0.0" {
		t.Fatalf("manifest.Project.Version = %q, want %q", manifest.Project.Version, "1.0.0")
	}
	if manifest.dir != dir {
		t.Fatalf("manifest.dir = %q, want %q", manifest.dir, dir)
	}
}

func TestFindManifestNotFound(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "main.arb")

	manifest, err := findManifest(filePath)
	if err != nil {
		t.Fatalf("findManifest (no manifest) error = %v, want nil", err)
	}
	if manifest != nil {
		t.Fatalf("findManifest (no manifest) = %+v, want nil", manifest)
	}
}

func TestModuleResolver(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "arbiter.toml"), []byte(`[project]
name = "testproj"
version = "0.1.0"
`), 0o644); err != nil {
		t.Fatalf("WriteFile arbiter.toml: %v", err)
	}

	fraudDir := filepath.Join(dir, "fraud")
	if err := os.MkdirAll(fraudDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	scoringContent := []byte(`rule FraudCheck { when { true } then Approved {} }`)
	if err := os.WriteFile(filepath.Join(fraudDir, "scoring.arb"), scoringContent, 0o644); err != nil {
		t.Fatalf("WriteFile scoring.arb: %v", err)
	}

	resolver := newModuleResolver(dir)
	source, resolvedPath, err := resolver.Resolve("fraud/scoring", dir)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if string(source) != string(scoringContent) {
		t.Fatalf("source = %q, want %q", source, scoringContent)
	}
	wantPath := filepath.Join(dir, "fraud", "scoring.arb")
	if resolvedPath != wantPath {
		t.Fatalf("resolvedPath = %q, want %q", resolvedPath, wantPath)
	}
}

func TestModuleResolverNotFound(t *testing.T) {
	dir := t.TempDir()
	resolver := newModuleResolver(dir)

	_, _, err := resolver.Resolve("nonexistent/module", dir)
	if err == nil {
		t.Fatal("expected error resolving non-existent import, got nil")
	}
	if !strings.Contains(err.Error(), "nonexistent/module") {
		t.Fatalf("error %q should contain import path %q", err.Error(), "nonexistent/module")
	}
}

// writeModuleFile writes a file inside a temp project directory, creating
// intermediate directories as needed.
func writeModuleFile(t *testing.T, root, relPath, content string) string {
	t.Helper()
	full := filepath.Join(root, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", full, err)
	}
	return full
}

// setupModuleProject creates a temp directory with arbiter.toml.
func setupModuleProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeModuleFile(t, dir, "arbiter.toml", `[project]
name = "testproj"
version = "0.1.0"
`)
	return dir
}

func TestModuleRejectsCircularImport(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "a.arb", `import "b"
rule ARule { when { true } then A {} }
`)
	writeModuleFile(t, dir, "b.arb", `import "a"
rule BRule { when { true } then B {} }
`)
	main := writeModuleFile(t, dir, "main.arb", `import "a"
rule Main { when { true } then M {} }
`)

	_, err := CompileFullFile(main)
	if err == nil {
		t.Fatal("expected circular import error, got nil")
	}
	if !strings.Contains(err.Error(), "circular") {
		t.Fatalf("expected error containing 'circular', got: %v", err)
	}
}

func TestModuleRejectsDuplicateNamespace(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "a/shared.arb", `rule AShared { when { true } then A {} }`)
	writeModuleFile(t, dir, "b/shared.arb", `rule BShared { when { true } then B {} }`)
	main := writeModuleFile(t, dir, "main.arb", `import "a/shared"
import "b/shared"
rule Main { when { true } then M {} }
`)

	_, err := CompileFullFile(main)
	if err == nil {
		t.Fatal("expected namespace collision error, got nil")
	}
	if !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("expected error containing 'namespace', got: %v", err)
	}
	if !strings.Contains(err.Error(), "shared") {
		t.Fatalf("expected error containing 'shared', got: %v", err)
	}
}

func TestModuleRejectsImportAndIncludeTogether(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "helper.arb", `rule Helper { when { true } then H {} }`)
	main := writeModuleFile(t, dir, "main.arb", `include "helper.arb"
import "helper"
rule Main { when { true } then M {} }
`)

	_, err := CompileFullFile(main)
	if err == nil {
		t.Fatal("expected error for mixing import and include, got nil")
	}
	if !strings.Contains(err.Error(), "import") && !strings.Contains(err.Error(), "include") {
		t.Fatalf("expected error mentioning import/include conflict, got: %v", err)
	}
}

func TestModuleDiamondDedup(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "d.arb", `rule DRule { when { true } then D {} }`)
	writeModuleFile(t, dir, "b.arb", `import "d"
rule BRule { when { true } then B {} }
`)
	writeModuleFile(t, dir, "c.arb", `import "d"
rule CRule { when { true } then C {} }
`)
	main := writeModuleFile(t, dir, "main.arb", `import "b"
import "c"
rule Main { when { true } then M {} }
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}

	// d's DRule should appear exactly once (namespaced as d.DRule).
	dRuleCount := 0
	for _, rule := range result.Ruleset.Rules {
		ev := vm.NewEvaluator(result.Ruleset, vm.NewStringPool(result.Ruleset.Constants.Strings()))
		name := ev.String(rule.NameIdx)
		if name == "d.DRule" {
			dRuleCount++
		}
	}
	if dRuleCount != 1 {
		t.Fatalf("expected d.DRule exactly once, found %d times", dRuleCount)
	}
}

func TestModuleQualifiedRequires(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "base.arb", `rule BaseCheck {
	when { user.score >= 700 }
	then Approved { level: "base" }
}
`)
	main := writeModuleFile(t, dir, "main.arb", `import "base"
rule Detail {
	requires base.BaseCheck
	when { user.tier == "gold" }
	then Detailed { level: "detail" }
}
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}

	ctx := map[string]any{
		"user": map[string]any{
			"score": 800.0,
			"tier":  "gold",
		},
	}
	dc := DataFromMap(ctx, &Program{Ruleset: result.Ruleset, Segments: result.Segments})
	matched, _, err := EvalGoverned(&Program{Ruleset: result.Ruleset, Segments: result.Segments}, dc, result.Segments, ctx)
	if err != nil {
		t.Fatalf("EvalGoverned: %v", err)
	}
	if len(matched) != 2 {
		names := make([]string, len(matched))
		for i, m := range matched {
			names[i] = m.Name
		}
		t.Fatalf("expected 2 matches, got %d: %v", len(matched), names)
	}
	if matched[0].Name != "base.BaseCheck" {
		t.Fatalf("expected first match = base.BaseCheck, got %s", matched[0].Name)
	}
	if matched[1].Name != "Detail" {
		t.Fatalf("expected second match = Detail, got %s", matched[1].Name)
	}
}

func TestModuleSimpleImport(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "shared.arb", `const LIMIT = 500
rule SharedRule {
	when { user.score >= LIMIT }
	then Shared { source: "module" }
}
`)
	main := writeModuleFile(t, dir, "main.arb", `import "shared"
rule MainRule {
	when { user.active == true }
	then Main { source: "root" }
}
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	if len(result.Ruleset.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(result.Ruleset.Rules))
	}

	ctx := map[string]any{
		"user": map[string]any{
			"score":  600.0,
			"active": true,
		},
	}
	prog := &Program{Ruleset: result.Ruleset, Segments: result.Segments}
	dc := DataFromMap(ctx, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 2 {
		t.Fatalf("expected 2 matches, got %d", len(matched))
	}
}

// TestModuleIntraModuleConstRefResolves guards against const references inside
// an imported module silently resolving to null after the module's const
// declarations are namespace-prefixed during merge.
func TestModuleIntraModuleConstRefResolves(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "shared.arb", `const LIMIT = 500
rule SharedRule {
	when { user.score >= LIMIT }
	then Shared { source: "module" }
}
`)
	main := writeModuleFile(t, dir, "main.arb", `import "shared"
rule MainRule { when { user.score >= 100000 } then Main { source: "root" } }
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	prog := &Program{Ruleset: result.Ruleset, Segments: result.Segments}

	// score 400 < LIMIT 500 → SharedRule must NOT match. If the const ref
	// dangles to null (the bug), 400 >= null evaluates true and it matches.
	ctx := map[string]any{"user": map[string]any{"score": 400.0}}
	matched, err := Eval(prog, DataFromMap(ctx, prog))
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 0 {
		t.Fatalf("score 400 < LIMIT 500 must not match; got %d (intra-module const resolved to null?)", len(matched))
	}
}

// TestModuleCrossModuleConstRefResolves guards against a qualified const
// reference (namespace.NAME) into an imported module resolving to null instead
// of the imported constant's value.
func TestModuleCrossModuleConstRefResolves(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "shared.arb", `const LIMIT = 500
`)
	main := writeModuleFile(t, dir, "main.arb", `import "shared"
rule MainRule {
	when { user.score >= shared.LIMIT }
	then Main { source: "root" }
}
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	prog := &Program{Ruleset: result.Ruleset, Segments: result.Segments}

	// Below the imported limit → must not match.
	low, err := Eval(prog, DataFromMap(map[string]any{"user": map[string]any{"score": 400.0}}, prog))
	if err != nil {
		t.Fatalf("Eval low: %v", err)
	}
	if len(low) != 0 {
		t.Fatalf("score 400 < shared.LIMIT 500 must not match; got %d (qualified const resolved to null?)", len(low))
	}

	// At/above the imported limit → must match.
	high, err := Eval(prog, DataFromMap(map[string]any{"user": map[string]any{"score": 600.0}}, prog))
	if err != nil {
		t.Fatalf("Eval high: %v", err)
	}
	if len(high) != 1 {
		t.Fatalf("score 600 >= shared.LIMIT 500 must match exactly once; got %d", len(high))
	}
}

// TestModuleImportedOutcomeSchemaValidates guards that outcome (and fact)
// schemas live in a single global namespace across modules, so an imported
// schema still validates the rule actions that reference it by bare name. If
// the schema name were namespace-prefixed while the action name was not, the
// lookup would miss and validation would silently skip.
func TestModuleImportedOutcomeSchemaValidates(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "shared.arb", `outcome Access { tier: string }
`)
	main := writeModuleFile(t, dir, "main.arb", `import "shared"
rule R { when { true } then Access { tier: "ok", bogus: 1 } }
`)

	_, err := CompileFullFile(main)
	if err == nil {
		t.Fatal("expected validation error for unknown field \"bogus\" against imported outcome schema; got nil (schema namespaced away?)")
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected error to mention unknown field \"bogus\", got: %v", err)
	}
}

// TestModuleImportedStrategyCandidateSegmentResolves guards that a strategy
// candidate's segment reference still resolves after the module merge
// namespaces the segment declaration. A premium user must select the
// segment-gated candidate rather than falling through to the else arm.
func TestModuleImportedStrategyCandidateSegmentResolves(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "route.arb", `segment Premium { user.tier == "premium" }
outcome Route { lane: string }
strategy Pick returns Route {
	when segment Premium { true } then Fast { lane: "fast" }
	else Slow { lane: "slow" }
}
`)
	main := writeModuleFile(t, dir, "main.arb", `import "route"
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	// The imported strategy is namespaced as route.Pick. A premium user must hit
	// the segment-gated Fast arm; a dangling candidate segment reference would
	// skip it and fall through to Slow.
	res, err := result.Strategies.Evaluate("route.Pick", map[string]any{
		"user": map[string]any{"tier": "premium"},
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Params["lane"] != "fast" {
		t.Fatalf("premium user should select Fast arm; got lane=%v (candidate segment ref dangled?)", res.Params["lane"])
	}
}

// TestModuleImportedInputSchemaMerges guards that an imported module's input
// schema is unioned into the program's input contract instead of being dropped
// after the conflict check, so fields it declares are still type-checked.
func TestModuleImportedInputSchemaMerges(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "order.arb", `input { order: { amount: number } }
`)
	main := writeModuleFile(t, dir, "main.arb", `import "order"
rule R { when { order.amount == "notanumber" } then Flag {} }
`)

	_, err := CompileFullFile(main)
	if err == nil {
		t.Fatal("expected type mismatch on imported number field vs string literal; got nil (imported input schema dropped?)")
	}
	if !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected a type-mismatch error, got: %v", err)
	}
}

// TestModuleRootLookupWhereOffset guards against offsetExprIDs failing to shift
// the Where/ElseVals ExprIDs of a lookup expression. The root module is offset
// by the imported modules' expression count, so a root-level lookup-with-where
// would otherwise point its where-clause at the wrong expression after merge.
func TestModuleRootLookupWhereOffset(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "pad.arb", `segment Filler { 1 > 2 }
segment Filler2 { 3 > 4 }
`)
	main := writeModuleFile(t, dir, "main.arb", `import "pad"
input { job: { height: number } }
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}
outcome Profile { bitrate: string }
rule Transcode {
    when { job.height >= 480 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height desc else { height: 0, bitrate: "800k" }
        bitrate: row.bitrate,
    }
}
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	prog := &Program{Ruleset: result.Ruleset, Segments: result.Segments}
	matched, err := Eval(prog, DataFromMap(map[string]any{"job": map[string]any{"height": 900.0}}, prog))
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected Transcode to match; got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "3800k" {
		t.Fatalf("height 900 should look up the 720 row (bitrate 3800k); got %v", matched[0].Params["bitrate"])
	}
}

// TestModuleCrossModuleTemplate verifies a template defined in an imported
// module can be used (by bare name — templates share a global namespace) from
// the importing module.
func TestModuleCrossModuleTemplate(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "risk.arb", `template HighRisk(score, cap) = score >= cap
`)
	main := writeModuleFile(t, dir, "main.arb", `import "risk"
input { tx: { score: number } }
outcome Deny { reason: string }
rule Block { when { HighRisk(tx.score, 80) } then Deny { reason: "x" } }
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}
	prog := &Program{Ruleset: result.Ruleset, Segments: result.Segments}

	hi, err := Eval(prog, DataFromMap(map[string]any{"tx": map[string]any{"score": 90.0}}, prog))
	if err != nil {
		t.Fatalf("Eval hi: %v", err)
	}
	if len(hi) != 1 {
		t.Fatalf("score 90 >= 80 via imported template should match; got %d", len(hi))
	}
	lo, err := Eval(prog, DataFromMap(map[string]any{"tx": map[string]any{"score": 50.0}}, prog))
	if err != nil {
		t.Fatalf("Eval lo: %v", err)
	}
	if len(lo) != 0 {
		t.Fatalf("score 50 >= 80 via imported template should not match; got %d", len(lo))
	}
}

func TestModuleImportWithAlias(t *testing.T) {
	dir := setupModuleProject(t)
	writeModuleFile(t, dir, "fraud/scoring.arb", `rule FraudCheck {
	when { tx.amount > 1000 }
	then Flagged {}
}
`)
	main := writeModuleFile(t, dir, "main.arb", `import "fraud/scoring" as fs
rule Main { when { true } then OK {} }
`)

	result, err := CompileFullFile(main)
	if err != nil {
		t.Fatalf("CompileFullFile: %v", err)
	}

	// The imported rule should be namespaced as "fs.FraudCheck".
	ev := vm.NewEvaluator(result.Ruleset, vm.NewStringPool(result.Ruleset.Constants.Strings()))
	found := false
	for _, rule := range result.Ruleset.Rules {
		name := ev.String(rule.NameIdx)
		if name == "fs.FraudCheck" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected rule named fs.FraudCheck from aliased import")
	}
}

func TestModuleImportRejectsTraversal(t *testing.T) {
	outer := t.TempDir()
	if err := os.WriteFile(filepath.Join(outer, "secret.arb"), []byte(`rule Secret { when { true } then Allow {} }`), 0o644); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(outer, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "arbiter.toml"), []byte("[project]\nname = \"p\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := writeModuleFile(t, proj, "main.arb", `import "../secret"
rule Main { when { true } then OK {} }
`)
	if _, err := CompileFullFile(main); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected traversal import error, got: %v", err)
	}
}

type memIncludeResolver map[string][]byte

func (m memIncludeResolver) Resolve(importPath, _ string) ([]byte, string, error) {
	src, ok := m[importPath]
	if !ok {
		return nil, "", fmt.Errorf("missing virtual import %q", importPath)
	}
	return src, "virtual://" + importPath + ".arb", nil
}

func TestModuleImportSupportsInMemoryResolver(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.arb")
	resolver := memIncludeResolver{
		"mod/scoring": []byte(`rule FraudCheck { when { tx.amount > 100 } then Flagged {} }`),
	}
	res, err := CompileFileSource(mainPath, []byte(`import "mod/scoring"
rule Main { when { true } then OK {} }
`), WithResolver(resolver))
	if err != nil {
		t.Fatalf("CompileFileSource with virtual resolver: %v", err)
	}
	ev := vm.NewEvaluator(res.Ruleset, vm.NewStringPool(res.Ruleset.Constants.Strings()))
	found := false
	for _, r := range res.Ruleset.Rules {
		if ev.String(r.NameIdx) == "scoring.FraudCheck" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected rule scoring.FraudCheck from in-memory resolver")
	}
}
