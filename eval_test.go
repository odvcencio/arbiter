package arbiter

import (
	"os"
	"path/filepath"
	"testing"

	"m31labs.dev/arbiter/vm"
)

func TestCompileAndEval(t *testing.T) {
	src := []byte(`
rule HighValue priority 1 {
    when {
        order.amount > 100
        and order.region == "US"
    }
    then ApplyDiscount {
        type: "percentage",
        amount: 10,
    }
}
`)

	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	rs := prog.Ruleset
	if len(rs.Rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(rs.Rules))
	}

	dc, err := DataFromJSON(`{"order":{"amount":200,"region":"US"}}`, prog)
	if err != nil {
		t.Fatalf("DataFromJSON: %v", err)
	}

	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Name != "HighValue" {
		t.Errorf("expected rule name HighValue, got %s", matched[0].Name)
	}
	if matched[0].Action != "ApplyDiscount" {
		t.Errorf("expected action ApplyDiscount, got %s", matched[0].Action)
	}
	if matched[0].Fallback {
		t.Error("expected match, not fallback")
	}
}

func TestCompileAndEvalFallback(t *testing.T) {
	src := []byte(`
rule FreeShipping priority 1 {
    when {
        cart.total >= 50
    }
    then ApplyShipping {
        cost: 0,
    }
    otherwise ApplyShipping {
        cost: 9.99,
    }
}
`)

	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// cart.total = 20, should NOT match condition, should fire fallback
	dc, err := DataFromJSON(`{"cart":{"total":20}}`, prog)
	if err != nil {
		t.Fatalf("DataFromJSON: %v", err)
	}

	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match (fallback), got %d", len(matched))
	}
	if !matched[0].Fallback {
		t.Error("expected fallback=true")
	}
	if matched[0].Action != "ApplyShipping" {
		t.Errorf("expected action ApplyShipping, got %s", matched[0].Action)
	}
}

func TestCompileJSONRulesAndEval(t *testing.T) {
	condJSON := `{"OpLogic":"&&","Conditions":[{"Operator":"==","Lhs":{"VarExpr":"fromId"},"Rhs":{"Const":{"StrConst":"HuangShan"}}},{"Operator":"LIST_IN","Lhs":{"VarExpr":"customerGroupId"},"Rhs":{"ConstList":[{"StrConst":"10549"},{"StrConst":"N"}]}}]}`
	actJSON := `{"ActionName":"approve","ParamMap":{"reason":{"Const":{"StrConst":"matched"}}}}`

	rules := []JSONRule{
		{Name: "rule1", Priority: 0, Condition: condJSON, Action: actJSON},
	}

	rs, err := CompileJSONRules(rules)
	if err != nil {
		t.Fatalf("CompileJSONRules: %v", err)
	}
	if len(rs.Rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(rs.Rules))
	}

	jsonProg := &Program{Ruleset: rs}
	dc, err := DataFromJSON(`{"fromId":"HuangShan","customerGroupId":"10549"}`, jsonProg)
	if err != nil {
		t.Fatalf("DataFromJSON: %v", err)
	}

	matched, err := Eval(jsonProg, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Name != "rule1" {
		t.Errorf("expected rule name rule1, got %s", matched[0].Name)
	}
	if matched[0].Action != "approve" {
		t.Errorf("expected action approve, got %s", matched[0].Action)
	}
}

func TestCompileJSONRulesAndEvalQuantifier(t *testing.T) {
	condJSON := `{"ForeachOperator":"FOREACH","ForeachLogic":"||","ForeachVar":"item","Lhs":{"VarExpr":"items"},"Condition":{"Operator":">","Lhs":{"VarExpr":"item"},"Rhs":{"Const":{"NumConst":0}}}}`
	actJSON := `{"ActionName":"approve"}`

	rs, err := CompileJSONRules([]JSONRule{{
		Name:      "rule1",
		Priority:  0,
		Condition: condJSON,
		Action:    actJSON,
	}})
	if err != nil {
		t.Fatalf("CompileJSONRules: %v", err)
	}

	jsonProg := &Program{Ruleset: rs}
	dc, err := DataFromJSON(`{"items":[-1,2]}`, jsonProg)
	if err != nil {
		t.Fatalf("DataFromJSON: %v", err)
	}

	matched, err := Eval(jsonProg, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
}

// TestEvalDebugBuildsFallbackAction guards against EvalDebug silently
// dropping a rule's `otherwise` fallback action. SPEC.md 2.1 says a fallback
// is always built on non-match, and Eval already does this (vm.go
// evalRuleSelection); EvalDebug's trace must report the same match.
func TestEvalDebugBuildsFallbackAction(t *testing.T) {
	prog, err := Compile([]byte(`
rule T {
	when { name == "alice" }
	then Greet { who: name }
	otherwise Greet { who: "stranger" }
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dc := DataFromMap(map[string]any{"name": "bob"}, prog)

	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 || !matched[0].Fallback {
		t.Fatalf("Eval: expected 1 fallback match, got %+v", matched)
	}

	debug := EvalDebug(prog, dc)
	if debug.Error != nil {
		t.Fatalf("EvalDebug: unexpected error: %v", debug.Error)
	}
	if len(debug.Matched) != len(matched) {
		t.Fatalf("EvalDebug: expected %d matched rules like Eval, got %d (%+v)", len(matched), len(debug.Matched), debug.Matched)
	}
	if len(debug.Matched) != 1 || !debug.Matched[0].Fallback {
		t.Fatalf("EvalDebug: expected 1 fallback match, got %+v", debug.Matched)
	}
	if debug.Matched[0].Action != matched[0].Action {
		t.Fatalf("EvalDebug: fallback action %q does not match Eval's %q", debug.Matched[0].Action, matched[0].Action)
	}
	if len(debug.Failed) != 0 {
		t.Fatalf("EvalDebug: fallback match must not also appear in Failed, got %+v", debug.Failed)
	}
}

func TestEvalDebugUsesWrappedPool(t *testing.T) {
	prog, err := Compile([]byte(`rule T { when { name == "alice" } then A {} }`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dc := DataFromMap(map[string]any{"name": "bob"}, prog)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("EvalDebug should not panic, got %v", r)
		}
	}()

	debug := EvalDebug(prog, dc)
	if len(debug.Matched) != 0 {
		t.Fatalf("expected 0 matches, got %d", len(debug.Matched))
	}
	if len(debug.Failed) != 1 {
		t.Fatalf("expected 1 failed rule, got %d", len(debug.Failed))
	}
}

func TestCompileTestdataRoundTrip(t *testing.T) {
	files := []string{"pricing.arb", "fraud.arb", "moderation.arb"}

	for _, f := range files {
		t.Run(f, func(t *testing.T) {
			path := filepath.Join("testdata", f)
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}

			prog, err := Compile(src)
			if err != nil {
				t.Fatalf("Compile(%s): %v", f, err)
			}
			rs := prog.Ruleset
			if len(rs.Rules) == 0 {
				t.Errorf("expected rules in %s, got 0", f)
			}
			t.Logf("%s: %d rules, %d instructions bytes, %d strings, %d numbers",
				f, len(rs.Rules), len(rs.Instructions),
				rs.Constants.StringCount(), rs.Constants.NumberCount())
		})
	}
}

func TestEvalIntoAndGovernedInto(t *testing.T) {
	src := []byte(`
tags "plain,gov"

segment high_value {
    order.total >= 100
}

rule Plain priority 5 tag "plain" {
    when { order.country == "US" }
    then TagPlain { ok: true }
}

rule VIP priority 10 tag "gov" {
    when segment high_value { order.country == "US" }
    then ApplyDiscount { pct: 15 }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	raw := map[string]any{
		"order": map[string]any{
			"total":   150.0,
			"country": "US",
		},
	}
	dc := DataFromMap(raw, prog)

	dst := make([]vm.MatchedRule, 0, 4)
	got, err := EvalInto(prog, dc, dst, WithTags("plain"))
	if err != nil {
		t.Fatalf("EvalInto: %v", err)
	}
	if len(got) != 1 || got[0].Name != "Plain" || got[0].Params["ok"] != true {
		t.Fatalf("unexpected EvalInto result: %+v", got)
	}

	govDst := make([]vm.MatchedRule, 0, 4)
	govGot, trace, err := EvalGovernedInto(prog, dc, prog.Segments, raw, govDst, WithTags("gov"))
	if err != nil {
		t.Fatalf("EvalGovernedInto: %v", err)
	}
	if trace == nil || len(trace.Steps) == 0 {
		t.Fatal("expected arbitrace steps from EvalGovernedInto")
	}
	if len(govGot) != 1 || govGot[0].Name != "VIP" || govGot[0].Params["pct"] != float64(15) {
		t.Fatalf("unexpected EvalGovernedInto result: %+v", govGot)
	}
}

func BenchmarkEvalSingleRuleInto(b *testing.B) {
	prog, err := Compile([]byte(`
rule LargeOrder priority 10 {
    when { order.total > 100 and order.country == "US" }
    then Flag { tier: "high" }
}
`))
	if err != nil {
		b.Fatal(err)
	}
	dc := DataFromMap(map[string]any{"order": map[string]any{"total": 250.0, "country": "US"}}, prog)
	dst := make([]vm.MatchedRule, 0, 4)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var evalErr error
		dst, evalErr = EvalInto(prog, dc, dst)
		if evalErr != nil || len(dst) != 1 {
			b.Fatalf("EvalInto: len=%d err=%v", len(dst), evalErr)
		}
	}
}
