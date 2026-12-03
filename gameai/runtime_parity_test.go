package gameai_test

import (
	"math"
	"testing"

	"m31labs.dev/arbiter"
	"m31labs.dev/arbiter/bundle/wire"
	"m31labs.dev/arbiter/gameai"
	"m31labs.dev/arbiter/vm"
)

func TestRuntimeMatchAgreesAcrossLoadPaths(t *testing.T) {
	compiled, err := arbiter.Compile([]byte(`
rule Cat { when { name matches "Cat" } then Act {} }
rule Dynamic { when { name matches pattern } then Act { ok: true, name: name } }
`))
	if err != nil {
		t.Fatal(err)
	}
	live, err := gameai.FromRuleset(compiled.Ruleset)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := wire.Marshal(compiled.Ruleset)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := gameai.Load(blob)
	if err != nil {
		t.Fatal(err)
	}
	if live.Digest() != loaded.Digest() {
		t.Fatal("program digests differ")
	}
	type view struct {
		Name    string `arb:"name"`
		Pattern string `arb:"pattern"`
	}
	for _, p := range []struct {
		name string
		prog *gameai.Program
	}{{"from ruleset", live}, {"from bundle", loaded}} {
		t.Run(p.name, func(t *testing.T) {
			brain, err := gameai.NewBrain[view](p.prog, []gameai.Spec{{Name: "act"}})
			if err != nil {
				t.Fatal(err)
			}
			d, err := brain.Decision("act")
			if err != nil {
				t.Fatal(err)
			}
			c, err := d.Decide(&view{Name: "dog", Pattern: "^dog$"}, 0)
			if err != nil || c.Rule() != "Dynamic" || c.Action() != "Act" || !c.Bool("ok") || c.Text("name") != "dog" {
				t.Fatalf("choice %q.%q with params %v, err %v", c.Rule(), c.Action(), c.Params(), err)
			}
		})
	}
}

func TestRuntimeUnorderedComparisonsAndRange(t *testing.T) {
	p := load(t, `
rule Ordered {
    when { let ratio = 1 / self.hp
           ratio >= 100 or ratio <= 0 or ratio > 100 or ratio < 0 }
    then Act {}
}
rule InRange { when { (1 / self.hp) between [0, 100] } then Act {} }
rule Safe { when { false } then Act {} otherwise Hold { attack: false } }
`)
	brain, err := gameai.NewBrain[unit](p, []gameai.Spec{{Name: "act"}})
	if err != nil {
		t.Fatal(err)
	}
	d := decision(t, brain, "act")
	for _, trace := range []*gameai.Trace{nil, {}} {
		c, err := d.Explain(&unit{}, 0, trace)
		if err != nil || c.Rule() != "Safe" || c.Action() != "Hold" || !c.Fallback() || c.Bool("attack") {
			t.Errorf("trace=%t: choice %q.%q, fallback=%t, err %v", trace != nil, c.Rule(), c.Action(), c.Fallback(), err)
		}
		v := unit{}
		v.Self.HP = 1
		c, err = d.Explain(&v, 0, trace)
		if err != nil || c.Rule() != "InRange" {
			t.Errorf("trace=%t: choice %q for finite ratio, err %v", trace != nil, c.Rule(), err)
		}
	}
}

func TestRuntimeCanonicalizesNaNMathResults(t *testing.T) {
	p := load(t, `rule R { when { true } then Act {
    rounded: round(self.hp), floor: floor(self.hp), ceil: ceil(self.hp), absolute: abs(self.hp)
} }`)
	brain, err := gameai.NewBrain[unit](p, []gameai.Spec{{Name: "act"}})
	if err != nil {
		t.Fatal(err)
	}
	d := decision(t, brain, "act")
	for _, bits := range []uint64{0x7ff0000000000001, 0xfff8000000000010} {
		v := unit{}
		v.Self.HP = math.Float64frombits(bits)
		c, err := d.Decide(&v, 0)
		if err != nil || !c.OK() {
			t.Fatalf("choice %q, err %v", c.Rule(), err)
		}
		for _, key := range []string{"rounded", "floor", "ceil", "absolute"} {
			if got, want := math.Float64bits(c.Number(key)), math.Float64bits(math.NaN()); got != want {
				t.Errorf("%s(%016x) = %016x, want %016x", key, bits, got, want)
			}
		}
	}
}

func TestRuntimeOrdersStringLookupColumns(t *testing.T) {
	p := load(t, `
table names {
    label: string | rank: number
    "Mango"       | 1
    "Zulu"        | 2
    "Alpha"       | 3
    "Alpha"       | 4
}
rule R { when { true } then Act {
    let lowest = lookup names where rank > 0 order by label asc
    let highest = lookup names where rank > 0 order by label desc
    low: lowest.label, tie: lowest.rank, high: highest.label
} }
`)
	brain, err := gameai.NewBrain[unit](p, []gameai.Spec{{Name: "act"}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := decision(t, brain, "act").Decide(&unit{}, 0)
	if err != nil || c.Text("low") != "Alpha" || c.Number("tie") != 3 || c.Text("high") != "Zulu" {
		t.Fatalf("low=%q tie=%g high=%q err=%v", c.Text("low"), c.Number("tie"), c.Text("high"), err)
	}
}

func TestRuntimeUsesLastAssignmentForDuplicateActionParams(t *testing.T) {
	p := load(t, `
rule Repeated { when { true } then Act { score: 99, score: 7 } }
rule Other { when { true } then Act { score: 10 } }
`)
	d, err := gameai.NewDecider(p, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := vm.DataFromMap(nil, p.Strings())
	first, err := d.Decide(ctx, gameai.First(), 0, nil)
	if err != nil || first.Rule() != "Repeated" || first.Number("score") != 7 {
		t.Fatalf("first = %q, score = %g, err = %v", first.Rule(), first.Number("score"), err)
	}
	best, err := d.Decide(ctx, gameai.Best("score"), 0, nil)
	if err != nil || best.Rule() != "Other" || best.Score() != 10 {
		t.Fatalf("best = %q, score = %g, err = %v", best.Rule(), best.Score(), err)
	}
}
