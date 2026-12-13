package conformance_test

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/bundle/wire"
	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/flags"
	"m31labs.dev/arbiter/gameai"
	"m31labs.dev/arbiter/gameai/build"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/strategy"
	"m31labs.dev/arbiter/vm"
)

type policyGenerator struct {
	rng *rand.Rand
}

func newPolicyGenerator(seed1, seed2 uint64) *policyGenerator {
	return &policyGenerator{
		rng: rand.New(rand.NewPCG(seed1, seed2)),
	}
}

var (
	genNumFields  = []string{"n0", "n1", "user.score", "order.amount", "user.age"}
	genStrFields  = []string{"s0", "user.tier", "order.region"}
	genBoolFields = []string{"b0", "b1", "user.vip"}
	genStrVals    = []string{"gold", "silver", "bronze", "us", "eu", "jp"}
	genNumConsts  = []string{"C_LOW", "C_MID", "C_HIGH"}
	genStrList    = "ALLOWED_TIERS"
	genNumList    = "HOT_CODES"
)

func (g *policyGenerator) numLit() int {
	return g.rng.IntN(120) - 20
}

func (g *policyGenerator) intLiteralExpr(n int) string {
	if n < 0 {
		return fmt.Sprintf("(0 - %d)", -n)
	}
	return fmt.Sprintf("%d", n)
}

func (g *policyGenerator) numAtom() string {
	switch g.rng.IntN(4) {
	case 0, 1:
		return genNumFields[g.rng.IntN(len(genNumFields))]
	case 2:
		return genNumConsts[g.rng.IntN(len(genNumConsts))]
	default:
		return g.intLiteralExpr(g.numLit())
	}
}

func (g *policyGenerator) arithExpr(depth int) string {
	if depth <= 0 || g.rng.IntN(3) == 0 {
		return g.numAtom()
	}
	left := g.arithExpr(depth - 1)
	right := g.numAtom()
	ops := []string{"+", "-", "*"}
	op := ops[g.rng.IntN(len(ops))]
	return fmt.Sprintf("(%s %s %s)", left, op, right)
}

func (g *policyGenerator) cmpExpr() string {
	switch g.rng.IntN(5) {
	case 0, 1:
		// Numeric comparison (with arithmetic).
		ops := []string{"==", "!=", "<", "<=", ">", ">="}
		op := ops[g.rng.IntN(len(ops))]
		return fmt.Sprintf("(%s %s %s)", g.arithExpr(1), op, g.arithExpr(1))
	case 2:
		// String comparison.
		f := genStrFields[g.rng.IntN(len(genStrFields))]
		v := genStrVals[g.rng.IntN(len(genStrVals))]
		op := "=="
		if g.rng.IntN(2) == 1 {
			op = "!="
		}
		return fmt.Sprintf("(%s %s %q)", f, op, v)
	case 3:
		// Boolean comparison or bare boolean.
		f := genBoolFields[g.rng.IntN(len(genBoolFields))]
		switch g.rng.IntN(3) {
		case 0:
			return f
		case 1:
			return fmt.Sprintf("(%s == true)", f)
		default:
			return fmt.Sprintf("(%s == false)", f)
		}
	default:
		// List membership `in`.
		if g.rng.IntN(2) == 0 {
			f := genStrFields[g.rng.IntN(len(genStrFields))]
			return fmt.Sprintf("(%s in %s)", f, genStrList)
		}
		f := genNumFields[g.rng.IntN(len(genNumFields))]
		return fmt.Sprintf("(%s in %s)", f, genNumList)
	}
}

func (g *policyGenerator) boolExpr(depth int) string {
	if depth <= 0 {
		return g.cmpExpr()
	}
	switch g.rng.IntN(4) {
	case 0:
		return g.cmpExpr()
	case 1:
		return fmt.Sprintf("(%s and %s)", g.boolExpr(depth-1), g.boolExpr(depth-1))
	case 2:
		return fmt.Sprintf("(%s or %s)", g.boolExpr(depth-1), g.boolExpr(depth-1))
	default:
		return fmt.Sprintf("(not %s)", g.boolExpr(depth-1))
	}
}

func (g *policyGenerator) genContext() map[string]any {
	pickNum := func() float64 {
		// Bias toward interesting boundaries & list values.
		choices := []int{-20, -5, 0, 1, 2, 5, 10, 15, 25, 50, 75, 100}
		if g.rng.IntN(3) == 0 {
			return float64(choices[g.rng.IntN(len(choices))])
		}
		return float64(g.rng.IntN(140) - 20)
	}
	pickStr := func() string {
		return genStrVals[g.rng.IntN(len(genStrVals))]
	}
	pickBool := func() bool {
		return g.rng.IntN(2) == 1
	}
	return map[string]any{
		"n0": pickNum(),
		"n1": pickNum(),
		"s0": pickStr(),
		"b0": pickBool(),
		"b1": pickBool(),
		"user": map[string]any{
			"score": pickNum(),
			"age":   pickNum(),
			"tier":  pickStr(),
			"vip":   pickBool(),
		},
		"order": map[string]any{
			"amount": pickNum(),
			"region": pickStr(),
		},
	}
}

type generatedPolicy struct {
	source   string
	governed bool
	flags    []string
	strategy string
}

func (g *policyGenerator) genPolicy(governed bool) generatedPolicy {
	var b strings.Builder

	cLow := g.rng.IntN(20)
	cMid := cLow + 10 + g.rng.IntN(25)
	cHigh := cMid + 15 + g.rng.IntN(40)
	fmt.Fprintf(&b, "const C_LOW = %s\n", g.intLiteralExpr(cLow))
	fmt.Fprintf(&b, "const C_MID = %s\n", g.intLiteralExpr(cMid))
	fmt.Fprintf(&b, "const C_HIGH = %s\n", g.intLiteralExpr(cHigh))
	fmt.Fprintf(&b, "const %s = [\"gold\", \"silver\", \"us\"]\n", genStrList)
	fmt.Fprintf(&b, "const %s = [1, 5, 10, 25, 50]\n\n", genNumList)

	numSegs := 2
	for i := 0; i < numSegs; i++ {
		fmt.Fprintf(&b, "segment seg_%d { %s }\n", i, g.boolExpr(1))
	}
	b.WriteByte('\n')

	// Rules (2 to 5).
	numRules := 2 + g.rng.IntN(4)
	priorities := []int{0, 1, 5, 10, 20}
	actions := []string{"Approve", "Review", "Flag", "Discount"}
	for i := 0; i < numRules; i++ {
		prio := priorities[g.rng.IntN(len(priorities))]
		act := actions[g.rng.IntN(len(actions))]
		fmt.Fprintf(&b, "rule r_%d priority %d {\n", i, prio)
		if governed && i > 0 && g.rng.IntN(3) == 0 {
			target := g.rng.IntN(i)
			fmt.Fprintf(&b, "    excludes r_%d\n", target)
		}
		if governed && g.rng.IntN(2) == 0 {
			seg := fmt.Sprintf("seg_%d", g.rng.IntN(numSegs))
			fmt.Fprintf(&b, "    when segment %s { %s }\n", seg, g.boolExpr(2))
		} else {
			fmt.Fprintf(&b, "    when { %s }\n", g.boolExpr(2))
		}
		fmt.Fprintf(&b, "    then %s { score: %s, tag: %q, ok: %s }\n",
			act, g.arithExpr(1), fmt.Sprintf("t_%d", i), g.boolExpr(1))
		if g.rng.IntN(3) == 0 {
			fmt.Fprintf(&b, "    otherwise Fallback { score: %s, tag: %q, ok: false }\n",
				g.arithExpr(1), fmt.Sprintf("fb_%d", i))
		}
		b.WriteString("}\n\n")
	}

	// Boolean flag and multivariate flag.
	b.WriteString("flag f_bool type boolean default false {\n")
	for i := 0; i < 2; i++ {
		variant := "true"
		if i == 1 && g.rng.IntN(2) == 0 {
			variant = "false"
		}
		if g.rng.IntN(2) == 0 {
			fmt.Fprintf(&b, "    when seg_%d { %s } then %s\n", g.rng.IntN(numSegs), g.boolExpr(1), variant)
		} else {
			fmt.Fprintf(&b, "    when { %s } then %s\n", g.boolExpr(1), variant)
		}
	}
	b.WriteString("}\n\n")

	b.WriteString(`flag f_multi type multivariate default "control" {
    variant "control" { weight: 10, label: "ctrl" }
    variant "treat_a" { weight: 20, label: "a" }
    variant "treat_b" { weight: 30, label: "b" }
`)
	variants := []string{"treat_a", "treat_b", "control"}
	for i := 0; i < 3; i++ {
		v := variants[g.rng.IntN(len(variants))]
		if g.rng.IntN(2) == 0 {
			fmt.Fprintf(&b, "    when seg_%d then %q\n", g.rng.IntN(numSegs), v)
		} else {
			fmt.Fprintf(&b, "    when { %s } then %q\n", g.boolExpr(1), v)
		}
	}
	b.WriteString("}\n\n")

	// Strategy with outcome.
	b.WriteString(`outcome StratOut {
    route: string
    score: number
    ok: bool
}

strategy route_strat returns StratOut {
`)
	numCands := 2 + g.rng.IntN(2)
	for i := 0; i < numCands; i++ {
		if g.rng.IntN(2) == 0 {
			fmt.Fprintf(&b, "    when segment seg_%d { %s } then Cand_%d { route: %q, score: %s, ok: %s }\n",
				g.rng.IntN(numSegs), g.boolExpr(1), i, fmt.Sprintf("route_%d", i), g.arithExpr(1), g.boolExpr(0))
		} else {
			fmt.Fprintf(&b, "    when { %s } then Cand_%d { route: %q, score: %s, ok: %s }\n",
				g.boolExpr(2), i, fmt.Sprintf("route_%d", i), g.arithExpr(1), g.boolExpr(0))
		}
	}
	fmt.Fprintf(&b, "    else Fallback { route: \"default\", score: %s, ok: %s }\n",
		g.arithExpr(1), g.boolExpr(0))
	b.WriteString("}\n")

	return generatedPolicy{
		source:   b.String(),
		governed: governed,
		flags:    []string{"f_bool", "f_multi"},
		strategy: "route_strat",
	}
}

func (g *policyGenerator) genGameAIPolicy() string {
	var b strings.Builder
	b.WriteString("tag \"act\"\n")
	cLow := g.rng.IntN(20)
	cMid := cLow + 5 + g.rng.IntN(30)
	fmt.Fprintf(&b, "const C_LOW = %s\n", g.intLiteralExpr(cLow))
	fmt.Fprintf(&b, "const C_MID = %s\n", g.intLiteralExpr(cMid))
	fmt.Fprintf(&b, "const C_HIGH = %s\n", g.intLiteralExpr(cMid+25))
	fmt.Fprintf(&b, "const %s = [\"gold\", \"silver\", \"us\"]\n", genStrList)
	fmt.Fprintf(&b, "const %s = [1, 5, 10, 25, 50]\n\n", genNumList)

	numRules := 2 + g.rng.IntN(4)
	actions := []string{"Attack", "Defend", "Retreat", "Hold"}
	for i := 0; i < numRules; i++ {
		act := actions[g.rng.IntN(len(actions))]
		fmt.Fprintf(&b, "rule g_%d tag \"act\" {\n", i)
		fmt.Fprintf(&b, "    when { %s }\n", g.boolExpr(2))
		fmt.Fprintf(&b, "    then %s { score: %s, label: %q, ready: %s }\n",
			act, g.arithExpr(1), fmt.Sprintf("act_%d", i), g.boolExpr(1))
		if g.rng.IntN(3) == 0 {
			fmt.Fprintf(&b, "    otherwise Idle { score: %s, label: %q, ready: false }\n",
				g.arithExpr(1), fmt.Sprintf("idle_%d", i))
		}
		b.WriteString("}\n\n")
	}
	return b.String()
}

func roundTripSegments(t *testing.T, segs *govern.SegmentSet) *govern.SegmentSet {
	t.Helper()
	out := govern.NewSegmentSet()
	if segs == nil {
		return out
	}
	for _, seg := range segs.All() {
		blob, err := wire.Marshal(seg.Ruleset)
		if err != nil {
			t.Fatalf("wire.Marshal segment %q: %v", seg.Name, err)
		}
		restored, err := wire.Unmarshal(blob)
		if err != nil {
			t.Fatalf("wire.Unmarshal segment %q: %v", seg.Name, err)
		}
		out.Add(&govern.CompiledSegment{
			Name:    seg.Name,
			Source:  seg.Source,
			Ruleset: restored,
		})
	}
	return out
}

func assertMatchedRulesEqual(t *testing.T, labelA string, a []vm.MatchedRule, labelB string, b []vm.MatchedRule) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("%s vs %s: match count %d != %d\n%s=%+v\n%s=%+v", labelA, labelB, len(a), len(b), labelA, a, labelB, b)
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Priority != b[i].Priority || a[i].Action != b[i].Action || a[i].Fallback != b[i].Fallback {
			t.Fatalf("%s vs %s rule[%d] header mismatch: %+v vs %+v", labelA, labelB, i, a[i], b[i])
		}
		if len(a[i].Params) != len(b[i].Params) {
			t.Fatalf("%s vs %s rule[%d] param count mismatch: %v vs %v", labelA, labelB, i, a[i].Params, b[i].Params)
		}
		for k, av := range a[i].Params {
			bv, ok := b[i].Params[k]
			if !ok {
				t.Fatalf("%s vs %s rule[%d] missing param %q", labelA, labelB, i, k)
			}
			if !valuesEqual(av, bv) {
				t.Fatalf("%s vs %s rule[%d] param %q mismatch: %#v != %#v", labelA, labelB, i, k, av, bv)
			}
		}
	}
}

func valuesEqual(a, b any) bool {
	fa, aNum := toFloat64(a)
	fb, bNum := toFloat64(b)
	if aNum && bNum {
		if math.IsNaN(fa) && math.IsNaN(fb) {
			return true
		}
		return fa == fb
	}
	return reflect.DeepEqual(a, b)
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func assertStrategyResultsEqual(t *testing.T, labelA string, a strategy.Result, labelB string, b strategy.Result) {
	t.Helper()
	if a.Strategy != b.Strategy || a.Outcome != b.Outcome || a.Selected != b.Selected {
		t.Fatalf("%s vs %s strategy mismatch: %+v vs %+v", labelA, labelB, a, b)
	}
	if !reflect.DeepEqual(a.Params, b.Params) {
		t.Fatalf("%s vs %s strategy params mismatch: %+v vs %+v", labelA, labelB, a.Params, b.Params)
	}
}

func vmValueToAny(v vm.Value, sp *vm.StringPool) any {
	switch v.Typ {
	case vm.TypeNull:
		return nil
	case vm.TypeBool:
		return v.Bool
	case vm.TypeNumber:
		return v.Num
	case vm.TypeString:
		if s, ok := v.Any.(string); ok {
			return s
		}
		return sp.Get(v.Str)
	default:
		return v.Any
	}
}

func gameaiMatchesToMatchedRules(matches []vm.Match, gp *gameai.Program) []vm.MatchedRule {
	out := make([]vm.MatchedRule, len(matches))
	sp := gp.Strings()
	rs := gp.Ruleset()
	for i, m := range matches {
		prio := 0
		if m.Rule >= 0 && m.Rule < len(rs.Rules) {
			prio = int(rs.Rules[m.Rule].Priority)
		}
		var params map[string]any
		if len(m.Params) > 0 {
			params = make(map[string]any, len(m.Params))
			for _, p := range m.Params {
				params[p.Key] = vmValueToAny(p.Value, sp)
			}
		}
		out[i] = vm.MatchedRule{
			Name:     m.Name,
			Priority: prio,
			Action:   m.Action,
			Fallback: m.Fallback,
			Params:   params,
		}
	}
	return out
}

func TestDifferential_GeneratedPolicies200Plus(t *testing.T) {
	const numPolicies = 240
	gen := newPolicyGenerator(0x1337CAFE, 0xBEEF2026)

	for i := 0; i < numPolicies; i++ {
		governed := i%2 == 1
		pol := gen.genPolicy(governed)

		prog, err := arbiter.Compile([]byte(pol.source))
		if err != nil {
			t.Fatalf("policy %d failed to compile: %v\nsource:\n%s", i, err, pol.source)
		}
		fl, err := flags.Load([]byte(pol.source))
		if err != nil {
			t.Fatalf("policy %d flags.Load failed: %v\nsource:\n%s", i, err, pol.source)
		}

		blob, err := wire.Marshal(prog.Ruleset)
		if err != nil {
			t.Fatalf("policy %d wire.Marshal failed: %v", i, err)
		}
		restored, err := wire.Unmarshal(blob)
		if err != nil {
			t.Fatalf("policy %d wire.Unmarshal failed: %v", i, err)
		}
		rtSegs := roundTripSegments(t, prog.Segments)
		rtProg := &arbiter.Program{Ruleset: restored, Segments: rtSegs}

		for c := 0; c < 2; c++ {
			ctx := gen.genContext()
			jsonBytes, err := json.Marshal(ctx)
			if err != nil {
				t.Fatalf("policy %d ctx %d json.Marshal: %v", i, c, err)
			}
			var jsonCtx map[string]any
			if err := json.Unmarshal(jsonBytes, &jsonCtx); err != nil {
				t.Fatalf("policy %d ctx %d json.Unmarshal: %v", i, c, err)
			}

			// 1. Rules equivalence across Direct VM / EvalGoverned, DataFromJSON, and wire round-trip.
			if !pol.governed {
				sp := vm.NewStringPool(prog.Ruleset.Constants.Strings())
				ev := vm.NewEvaluator(prog.Ruleset, sp)

				matchedMap, err := ev.EvalSelection(prog.Ruleset.Rules, vm.DataFromMap(ctx, sp))
				if err != nil {
					t.Fatalf("policy %d ctx %d direct vm.DataFromMap: %v", i, c, err)
				}

				dcJSON, err := vm.DataFromJSON(string(jsonBytes), sp)
				if err != nil {
					t.Fatalf("policy %d ctx %d vm.DataFromJSON: %v", i, c, err)
				}
				matchedJSON, err := ev.EvalSelection(prog.Ruleset.Rules, dcJSON)
				if err != nil {
					t.Fatalf("policy %d ctx %d eval JSON: %v", i, c, err)
				}
				assertMatchedRulesEqual(t, "map", matchedMap, "json", matchedJSON)

				spRT := vm.NewStringPool(restored.Constants.Strings())
				evRT := vm.NewEvaluator(restored, spRT)
				matchedRTMap, err := evRT.EvalSelection(restored.Rules, vm.DataFromMap(ctx, spRT))
				if err != nil {
					t.Fatalf("policy %d ctx %d wire round-trip map: %v", i, c, err)
				}
				assertMatchedRulesEqual(t, "map", matchedMap, "wire-map", matchedRTMap)

				dcRTJSON, err := vm.DataFromJSON(string(jsonBytes), spRT)
				if err != nil {
					t.Fatalf("policy %d ctx %d wire round-trip DataFromJSON: %v", i, c, err)
				}
				matchedRTJSON, err := evRT.EvalSelection(restored.Rules, dcRTJSON)
				if err != nil {
					t.Fatalf("policy %d ctx %d wire round-trip JSON: %v", i, c, err)
				}
				assertMatchedRulesEqual(t, "map", matchedMap, "wire-json", matchedRTJSON)
			} else {
				matchedMap, _, err := arbiter.EvalGoverned(prog, arbiter.DataFromMap(ctx, prog), prog.Segments, ctx)
				if err != nil {
					t.Fatalf("policy %d ctx %d EvalGoverned map: %v", i, c, err)
				}

				dcJSON, err := arbiter.DataFromJSON(string(jsonBytes), prog)
				if err != nil {
					t.Fatalf("policy %d ctx %d arbiter.DataFromJSON: %v", i, c, err)
				}
				matchedJSON, _, err := arbiter.EvalGoverned(prog, dcJSON, prog.Segments, jsonCtx)
				if err != nil {
					t.Fatalf("policy %d ctx %d EvalGoverned json: %v", i, c, err)
				}
				assertMatchedRulesEqual(t, "gov-map", matchedMap, "gov-json", matchedJSON)

				matchedRT, _, err := arbiter.EvalGoverned(rtProg, arbiter.DataFromMap(ctx, rtProg), rtSegs, ctx)
				if err != nil {
					t.Fatalf("policy %d ctx %d EvalGoverned wire round-trip: %v", i, c, err)
				}
				assertMatchedRulesEqual(t, "gov-map", matchedMap, "gov-wire", matchedRT)
			}

			// 2. Flag variant equivalence across map and JSON-round-tripped context.
			for _, fname := range pol.flags {
				vMap := fl.Variant(fname, ctx)
				vJSON := fl.Variant(fname, jsonCtx)
				if !reflect.DeepEqual(vMap, vJSON) {
					t.Fatalf("policy %d ctx %d flag %s map vs json mismatch: %+v != %+v", i, c, fname, vMap, vJSON)
				}
			}

			// 3. Strategy outcome equivalence across map and JSON-round-tripped context.
			sMap, err := prog.Strategies.Evaluate(pol.strategy, ctx)
			if err != nil {
				t.Fatalf("policy %d ctx %d strategy map: %v", i, c, err)
			}
			sJSON, err := prog.Strategies.Evaluate(pol.strategy, jsonCtx)
			if err != nil {
				t.Fatalf("policy %d ctx %d strategy json: %v", i, c, err)
			}
			assertStrategyResultsEqual(t, "strat-map", sMap, "strat-json", sJSON)
		}
	}
}

func TestDifferential_GameAIIntegerProfile100Plus(t *testing.T) {
	const numPolicies = 120
	gen := newPolicyGenerator(0x9E3779B97F4A7C15, 0xCAFEBABE12345678)

	for i := 0; i < numPolicies; i++ {
		src := gen.genGameAIPolicy()

		prog, err := arbiter.Compile([]byte(src))
		if err != nil {
			t.Fatalf("gameai policy %d failed compile: %v\nsource:\n%s", i, err, src)
		}
		if errs := compiler.Errors(compiler.CheckIntegerProfile(prog.Ruleset)); len(errs) > 0 {
			t.Fatalf("gameai policy %d integer profile violations: %v\nsource:\n%s", i, errs, src)
		}

		// Compile via gameai/build and also via wire.Marshal -> gameai.Load.
		built, err := build.Compile([]byte(src), build.Options{KeepNames: true})
		if err != nil {
			t.Fatalf("gameai policy %d build.Compile: %v", i, err)
		}
		blob, err := wire.Marshal(prog.Ruleset)
		if err != nil {
			t.Fatalf("gameai policy %d wire.Marshal: %v", i, err)
		}
		gp, err := gameai.Load(blob)
		if err != nil {
			t.Fatalf("gameai policy %d gameai.Load: %v", i, err)
		}
		if gp.Digest() != built.Program.Digest() {
			t.Fatalf("gameai policy %d digest mismatch between wire.Marshal and build.Compile", i)
		}

		decider, err := gameai.NewDecider(gp, "act")
		if err != nil {
			t.Fatalf("gameai policy %d NewDecider: %v", i, err)
		}

		sp := vm.NewStringPool(prog.Ruleset.Constants.Strings())
		evInt := vm.NewEvaluator(prog.Ruleset, sp)
		evInt.SetNumericProfile(vm.NumericInteger)
		evDefault := vm.NewEvaluator(prog.Ruleset, sp)
		evDefault.SetNumericProfile(vm.NumericDefault)

		for c := 0; c < 2; c++ {
			ctx := gen.genContext()
			jsonBytes, err := json.Marshal(ctx)
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d json.Marshal: %v", i, c, err)
			}

			// Direct arbiter.Compile + integer profile evaluator.
			matchedInt, err := evInt.EvalSelection(prog.Ruleset.Rules, vm.DataFromMap(ctx, sp))
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d integer eval: %v", i, c, err)
			}
			matchedDef, err := evDefault.EvalSelection(prog.Ruleset.Rules, vm.DataFromMap(ctx, sp))
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d default eval: %v", i, c, err)
			}
			assertMatchedRulesEqual(t, "vm-int", matchedInt, "vm-default", matchedDef)

			// gameai Eval (all matching rules in declaration order) via Map and JSON contexts.
			gaMatchesMap, err := decider.Eval(vm.DataFromMap(ctx, gp.Strings()), nil)
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d decider.Eval map: %v", i, c, err)
			}
			assertMatchedRulesEqual(t, "vm-int", matchedInt, "gameai-map", gameaiMatchesToMatchedRules(gaMatchesMap, gp))

			dcGameJSON, err := vm.DataFromJSON(string(jsonBytes), gp.Strings())
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d DataFromJSON: %v", i, c, err)
			}
			gaMatchesJSON, err := decider.Eval(dcGameJSON, nil)
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d decider.Eval json: %v", i, c, err)
			}
			assertMatchedRulesEqual(t, "vm-int", matchedInt, "gameai-json", gameaiMatchesToMatchedRules(gaMatchesJSON, gp))

			// gameai First selection parity.
			firstChoice, err := decider.Decide(vm.DataFromMap(ctx, gp.Strings()), gameai.First(), 0, nil)
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d Decide(First): %v", i, c, err)
			}
			if len(matchedInt) == 0 {
				if firstChoice.OK() {
					t.Fatalf("gameai policy %d ctx %d First selected %q when no rules matched", i, c, firstChoice.Rule())
				}
			} else if !firstChoice.OK() || firstChoice.Rule() != matchedInt[0].Name || firstChoice.Action() != matchedInt[0].Action || firstChoice.Fallback() != matchedInt[0].Fallback {
				t.Fatalf("gameai policy %d ctx %d First=%q.%q (fb=%v) != %+v",
					i, c, firstChoice.Rule(), firstChoice.Action(), firstChoice.Fallback(), matchedInt[0])
			}

			// gameai Best("score") selection parity.
			bestChoice, err := decider.Decide(vm.DataFromMap(ctx, gp.Strings()), gameai.Best("score"), 0, nil)
			if err != nil {
				t.Fatalf("gameai policy %d ctx %d Decide(Best): %v", i, c, err)
			}
			bestIdx := -1
			bestScore := 0.0
			for idx, m := range matchedInt {
				if s, ok := toFloat64(m.Params["score"]); ok {
					if bestIdx < 0 || s > bestScore {
						bestIdx = idx
						bestScore = s
					}
				}
			}
			if bestIdx < 0 {
				if bestChoice.OK() {
					t.Fatalf("gameai policy %d ctx %d Best selected %q when no scored rules matched", i, c, bestChoice.Rule())
				}
			} else if !bestChoice.OK() || bestChoice.Rule() != matchedInt[bestIdx].Name || bestChoice.Score() != bestScore {
				t.Fatalf("gameai policy %d ctx %d Best=%q (score=%v) != %q (score=%v)",
					i, c, bestChoice.Rule(), bestChoice.Score(), matchedInt[bestIdx].Name, bestScore)
			}
		}
	}
}
