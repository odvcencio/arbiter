package arbiter

import (
	"os"
	"strings"
	"testing"

	"m31labs.dev/arbiter/ir"
)

func lowerTestIR(t *testing.T, src string) *ir.Program {
	t.Helper()
	lang, tree, err := parseSourceTree([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	defer tree.Release()
	prog, err := ir.LowerChecked(tree.RootNode(), []byte(src), lang)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	ir.FoldConstants(prog)
	return prog
}

func diagsContain(diags []Diagnostic, sub string) bool {
	for _, d := range diags {
		if strings.Contains(d.Message, sub) && d.Severity == DiagWarning && d.Line >= 1 && d.Col >= 1 {
			return true
		}
	}
	return false
}

func TestAnalyzeContradictoryConjunctionsPositive(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "string equality mismatch",
			src:  `rule R { when { tier == "gold" and tier == "silver" } then Allow {} }`,
		},
		{
			name: "bool equality mismatch",
			src:  `rule R { when { active == true and active == false } then Allow {} }`,
		},
		{
			name: "number equality mismatch",
			src:  `rule R { when { code == 1 and code == 2 } then Allow {} }`,
		},
		{
			name: "numeric range gt and lt",
			src:  `rule R { when { score > 10 and score < 5 } then Allow {} }`,
		},
		{
			name: "numeric range gt and lt equal boundary",
			src:  `rule R { when { score > 10 and score < 10 } then Allow {} }`,
		},
		{
			name: "numeric range gte and lt equal boundary",
			src:  `rule R { when { score >= 10 and score < 10 } then Allow {} }`,
		},
		{
			name: "numeric range gt and lte equal boundary",
			src:  `rule R { when { score > 10 and score <= 10 } then Allow {} }`,
		},
		{
			name: "numeric range gte and eq below",
			src:  `rule R { when { score >= 10 and score == 5 } then Allow {} }`,
		},
		{
			name: "flipped literal range",
			src:  `rule R { when { 10 < score and score <= 5 } then Allow {} }`,
		},
		{
			name: "between contradiction",
			src:  `rule R { when { score between [10, 20] and score < 5 } then Allow {} }`,
		},
		{
			name: "E and not E",
			src:  `rule R { when { (score > 10) and not (score > 10) } then Allow {} }`,
		},
		{
			name: "bare bool and not bool",
			src:  `rule R { when { user.vip and not user.vip } then Allow {} }`,
		},
		{
			name: "flag rule contradiction",
			src: `flag f type boolean default false {
				when { count > 5 and count < 2 } then true
			}`,
		},
		{
			name: "strategy candidate contradiction",
			src: `outcome O { v: string }
			strategy S returns O {
				when { tier == "a" and tier == "b" } then A { v: "1" }
				else B { v: "2" }
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Compile([]byte(tc.src))
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if !warningsContain(p, "contradictory condition") {
				t.Fatalf("expected contradictory condition warning, got %+v", p.Warnings)
			}
		})
	}
}

func TestAnalyzeContradictoryConjunctionsNegative(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "disjoint or branches",
			src:  `rule R { when { (score > 10 and score < 50) or (score > 100 and score < 200) } then Allow {} }`,
		},
		{
			name: "tight closed interval",
			src:  `rule R { when { score >= 10 and score <= 10 } then Allow {} }`,
		},
		{
			name: "open satisfiable interval",
			src:  `rule R { when { score > 5 and score < 10 } then Allow {} }`,
		},
		{
			name: "tautology or",
			src:  `rule R { when { user.vip or not user.vip } then Allow {} }`,
		},
		{
			name: "distinct fields",
			src:  `rule R { when { a == 1 and b == 2 and c > 10 and d < 5 } then Allow {} }`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Compile([]byte(tc.src))
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if len(p.Warnings) != 0 {
				t.Fatalf("expected zero warnings, got %+v", p.Warnings)
			}
		})
	}
}

func TestAnalyzeEqualPriorityRuleConflicts(t *testing.T) {
	t.Run("unconditional conflict", func(t *testing.T) {
		p, err := Compile([]byte(`
rule R1 priority 10 { when { true } then Allow {} }
rule R2 priority 10 { when { true } then Deny {} }
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "conflicts with equal-priority rule") {
			t.Fatalf("expected conflict warning, got %+v", p.Warnings)
		}
	})

	t.Run("identical segment and condition conflict", func(t *testing.T) {
		p, err := Compile([]byte(`
segment VIP { user.vip == true }
rule R1 priority 5 { when segment VIP { order.amount > 100 } then Approve {} }
rule R2 priority 5 { when segment VIP { order.amount > 100 } then Block {} }
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "conflicts with equal-priority rule") {
			t.Fatalf("expected conflict warning, got %+v", p.Warnings)
		}
	})

	t.Run("commutative equality condition conflict", func(t *testing.T) {
		p, err := Compile([]byte(`
rule R1 { when { tier == "gold" } then Pass {} }
rule R2 { when { "gold" == tier } then Reject {} }
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "conflicts with equal-priority rule") {
			t.Fatalf("expected conflict warning, got %+v", p.Warnings)
		}
	})

	t.Run("separated by excludes", func(t *testing.T) {
		p, err := Compile([]byte(`
rule R1 priority 10 { when { true } then Allow {} }
rule R2 priority 10 { excludes R1 when { true } then Deny {} }
`))
		if err != nil {
			t.Fatal(err)
		}
		if warningsContain(p, "conflicts") {
			t.Fatalf("unexpected conflict warning when excludes is set: %+v", p.Warnings)
		}
	})

	t.Run("separated by priority", func(t *testing.T) {
		p, err := Compile([]byte(`
rule R1 priority 10 { when { true } then Allow {} }
rule R2 priority 20 { when { true } then Deny {} }
`))
		if err != nil {
			t.Fatal(err)
		}
		if warningsContain(p, "conflicts") {
			t.Fatalf("unexpected conflict warning when priorities differ: %+v", p.Warnings)
		}
	})

	t.Run("separated by kill switch rollout window or let", func(t *testing.T) {
		for _, src := range []string{
			`rule R1 { kill_switch on when { true } then Allow {} }
			 rule R2 { when { true } then Deny {} }`,
			`rule R1 { rollout 50 when { true } then Allow {} }
			 rule R2 { when { true } then Deny {} }`,
			`rule R1 { active_from 2026-01-01T00:00:00Z when { true } then Allow {} }
			 rule R2 { when { true } then Deny {} }`,
			`rule R1 { when { let a = x > 1 a } then Allow {} }
			 rule R2 { when { let a = y > 1 a } then Deny {} }`,
			`rule R1 { when { true } then Allow {} }
			 rule R2 { when { true } then Approve {} }`,
		} {
			p, err := Compile([]byte(src))
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if warningsContain(p, "conflicts") {
				t.Fatalf("unexpected conflict warning for:\n%s\ngot %+v", src, p.Warnings)
			}
		}
	})
}

func TestAnalyzeDuplicateShadowedArms(t *testing.T) {
	t.Run("duplicate strategy candidate", func(t *testing.T) {
		p, err := Compile([]byte(`
outcome O { v: string }
segment US { country == "US" }
strategy S returns O {
	when segment US { tier == "gold" } then First { v: "1" }
	when segment US { tier == "gold" } then Second { v: "2" }
	else Fallback { v: "3" }
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "shadowed by earlier candidate First") {
			t.Fatalf("expected shadowed candidate warning, got %+v", p.Warnings)
		}
	})

	t.Run("strategy earlier rollout does not shadow", func(t *testing.T) {
		p, err := Compile([]byte(`
outcome O { v: string }
strategy S returns O {
	rollout 50 when { tier == "gold" } then First { v: "1" }
	when { tier == "gold" } then Second { v: "2" }
	else Fallback { v: "3" }
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if warningsContain(p, "shadowed") {
			t.Fatalf("unexpected shadowed warning with rollout: %+v", p.Warnings)
		}
	})

	t.Run("strategy earlier kill_switch on or window does not shadow", func(t *testing.T) {
		for _, src := range []string{
			`outcome O { v: string }
			 strategy S returns O {
				kill_switch on when { tier == "gold" } then First { v: "1" }
				when { tier == "gold" } then Second { v: "2" }
				else Fallback { v: "3" }
			 }`,
			`outcome O { v: string }
			 strategy S returns O {
				active_from 2026-01-01T00:00:00Z when { tier == "gold" } then First { v: "1" }
				when { tier == "gold" } then Second { v: "2" }
				else Fallback { v: "3" }
			 }`,
		} {
			p, err := Compile([]byte(src))
			if err != nil {
				t.Fatal(err)
			}
			if warningsContain(p, "shadowed") {
				t.Fatalf("unexpected shadowed warning: %+v", p.Warnings)
			}
		}
	})

	t.Run("duplicate flag rule", func(t *testing.T) {
		p, err := Compile([]byte(`
segment Beta { user.beta == true }
flag f type boolean default false {
	when Beta { user.age >= 18 } then true
	when Beta { user.age >= 18 } then false
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "shadowed by earlier rule 0") {
			t.Fatalf("expected shadowed flag rule warning, got %+v", p.Warnings)
		}
	})

	t.Run("flag unconditional rule shadows later", func(t *testing.T) {
		p, err := Compile([]byte(`
flag f type boolean default false {
	when { true } then true
	when { user.vip == true } then false
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if !warningsContain(p, "shadowed") {
			t.Fatalf("expected shadowed flag rule warning, got %+v", p.Warnings)
		}
	})

	t.Run("flag earlier rollout does not shadow", func(t *testing.T) {
		p, err := Compile([]byte(`
flag f type boolean default false {
	rollout 25 when { user.vip == true } then true
	when { user.vip == true } then false
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if warningsContain(p, "shadowed") {
			t.Fatalf("unexpected shadowed warning with rollout: %+v", p.Warnings)
		}
	})
}

func TestAnalyzeUncoveredBooleanStrategies(t *testing.T) {
	t.Run("uncovered false branch with eq true", func(t *testing.T) {
		prog := lowerTestIR(t, `
outcome O { v: string }
strategy S returns O {
	when { user.vip == true } then VIP { v: "vip" }
}
`)
		diags := detectDeadCode(prog)
		if !diagsContain(diags, "without covering user.vip == false or else") {
			t.Fatalf("expected uncovered false branch warning, got %+v", diags)
		}
	})

	t.Run("uncovered false branch with bare boolean", func(t *testing.T) {
		prog := lowerTestIR(t, `
outcome O { v: string }
strategy S returns O {
	when { user.vip } then VIP { v: "vip" }
}
`)
		diags := detectDeadCode(prog)
		if !diagsContain(diags, "without covering user.vip == false or else") {
			t.Fatalf("expected uncovered false branch warning, got %+v", diags)
		}
	})

	t.Run("uncovered true branch with not", func(t *testing.T) {
		prog := lowerTestIR(t, `
outcome O { v: string }
strategy S returns O {
	when { not user.vip } then Regular { v: "reg" }
}
`)
		diags := detectDeadCode(prog)
		if !diagsContain(diags, "without covering user.vip == true or else") {
			t.Fatalf("expected uncovered true branch warning, got %+v", diags)
		}
	})

	t.Run("covered when both true and false arms exist", func(t *testing.T) {
		prog := lowerTestIR(t, `
outcome O { v: string }
strategy S returns O {
	when { user.vip == true } then VIP { v: "vip" }
	when { not user.vip } then Regular { v: "reg" }
}
`)
		diags := detectDeadCode(prog)
		if diagsContain(diags, "without covering") {
			t.Fatalf("unexpected uncovered boolean warning: %+v", diags)
		}
	})

	t.Run("covered when else arm exists", func(t *testing.T) {
		p, err := Compile([]byte(`
outcome O { v: string }
strategy S returns O {
	when { user.vip == true } then VIP { v: "vip" }
	else Regular { v: "reg" }
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if warningsContain(p, "without covering") {
			t.Fatalf("unexpected uncovered boolean warning with else: %+v", p.Warnings)
		}
	})
}

func TestAnalyzeRepoTestdataFixturesClean(t *testing.T) {
	for _, path := range []string{
		"testdata/fraud.arb",
		"testdata/moderation.arb",
		"testdata/pricing.arb",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		p, err := Compile(data)
		if err != nil {
			t.Fatalf("compile %s: %v", path, err)
		}
		if len(p.Warnings) != 0 {
			t.Errorf("%s produced unexpected warnings: %+v", path, p.Warnings)
		}
	}
}
