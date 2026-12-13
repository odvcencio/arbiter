package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	dec "m31labs.dev/arbiter/decimal"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/units"
	"m31labs.dev/arbiter/vm"
)

func benchmarkPerFactProgram(t testing.TB) *Program {
	t.Helper()
	p, err := Compile([]byte(`
expert rule FlagHighScore priority 10 per_fact {
	when {
		any item in facts.Item {
			item.score >= 90 and input.enabled == true
		}
	}
	then emit HighScore {
		key: item.key,
		score: item.score,
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return p
}

func benchmarkPerFactData(n int) []Fact {
	facts := make([]Fact, n)
	for i := 0; i < n; i++ {
		score := float64((i * 17) % 100)
		facts[i] = Fact{
			Type: "Item",
			Key:  fmt.Sprintf("item-%04d", i),
			Fields: map[string]any{
				"score": score,
				"tier":  "standard",
			},
		}
	}
	return facts
}

func BenchmarkSessionPerFact(b *testing.B) {
	program := benchmarkPerFactProgram(b)
	envelope := map[string]any{
		"input": map[string]any{"enabled": true},
	}

	for _, n := range []int{100, 1000} {
		facts := benchmarkPerFactData(n)

		b.Run(fmt.Sprintf("eval/%d", n), func(b *testing.B) {
			s := NewSession(program, envelope, facts, Options{})
			s.prepareRun()
			s.clearDirtyFacts()
			s.refreshContextView(true, nil)
			rc := govern.NewRequestCache(s.program.segments, s.evalCtx)
			rc.SetNumericProfile(s.opts.NumericProfile)
			header := s.program.ruleset.Rules[0]
			rule := s.program.rules[0]

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.evaluator.ResetBudget()
				matches, err := s.evalPerFact(rule, header, s.evaluator, s.dc, rc)
				if err != nil {
					b.Fatalf("evalPerFact: %v", err)
				}
				if len(matches) == 0 {
					b.Fatalf("expected matches")
				}
			}
		})

		b.Run(fmt.Sprintf("run/%d", n), func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := NewSession(program, envelope, facts, Options{}).Run(ctx)
				if err != nil {
					b.Fatalf("Run: %v", err)
				}
				if len(res.Outcomes) == 0 {
					b.Fatalf("expected outcomes")
				}
			}
		})
	}
}

func TestPerFactOrderingDeterministicBySortedKey(t *testing.T) {
	p, err := Compile([]byte(`
expert rule EmitEach priority 10 per_fact {
	when {
		any item in facts.Item { item.active == true }
	}
	then emit Seen {
		key: item.key,
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	facts := []Fact{
		{Type: "Item", Key: "z", Fields: map[string]any{"active": true}},
		{Type: "Item", Key: "a", Fields: map[string]any{"active": true}},
		{Type: "Item", Key: "m", Fields: map[string]any{"active": false}},
		{Type: "Item", Key: "c", Fields: map[string]any{"active": true}},
		{Type: "Item", Key: "b", Fields: map[string]any{"active": true}},
	}

	for run := 0; run < 10; run++ {
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		var got []string
		for _, out := range res.Outcomes {
			k, _ := out.Params["key"].(string)
			got = append(got, k)
		}
		want := []string{"a", "b", "c", "z"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("run %d order = %v, want %v", run, got, want)
		}
	}
}

func TestPerFactExternalAndDerivedFacts(t *testing.T) {
	p, err := Compile([]byte(`
expert rule DeriveFlagged priority 20 per_fact {
	when {
		any ord in facts.Order { ord.amount >= input.limit }
	}
	then assert Flagged {
		key: ord.key,
		amount: ord.amount,
	}
}

expert rule EmitReview priority 10 per_fact {
	when {
		any flg in facts.Flagged { flg.amount > 0 }
		and any cfg in facts.Config { cfg.notify == true }
	}
	then emit Review {
		key: flg.key,
		amount: flg.amount,
		channel: cfg.channel,
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	facts := []Fact{
		{Type: "Config", Key: "default", Fields: map[string]any{"notify": true, "channel": "ops"}},
		{Type: "Order", Key: "ord-2", Fields: map[string]any{"amount": 250.0}},
		{Type: "Order", Key: "ord-1", Fields: map[string]any{"amount": 50.0}},
		{Type: "Order", Key: "ord-3", Fields: map[string]any{"amount": 150.0}},
	}
	env := map[string]any{"input": map[string]any{"limit": 100.0}}

	res, err := NewSession(p, env, facts, Options{}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Outcomes) != 2 {
		t.Fatalf("outcomes = %+v, activations = %+v, want 2", res.Outcomes, res.Activations)
	}
	if res.Outcomes[0].Params["key"] != "ord-2" || res.Outcomes[1].Params["key"] != "ord-3" {
		t.Fatalf("unexpected outcomes: %+v", res.Outcomes)
	}
	if res.Outcomes[0].Params["channel"] != "ops" {
		t.Fatalf("expected Config channel ops, got %+v", res.Outcomes[0].Params)
	}
}

func TestPerFactOwnMutationIgnoringSelf(t *testing.T) {
	t.Run("modify_own_fact_type", func(t *testing.T) {
		p, err := Compile([]byte(`
expert rule ProcessItem priority 10 per_fact {
	when {
		any item in facts.Item { item.status == "new" }
	}
	then modify Item {
		key: item.key
		set {
			status: "done",
		}
	}
}
`))
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		facts := []Fact{
			{Type: "Item", Key: "k2", Fields: map[string]any{"status": "new"}},
			{Type: "Item", Key: "k1", Fields: map[string]any{"status": "new"}},
			{Type: "Item", Key: "k3", Fields: map[string]any{"status": "keep"}},
		}
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StopQuiescent {
			t.Fatalf("stop reason = %s, want quiescent", res.StopReason)
		}
		got := make(map[string]any, len(res.Facts))
		for _, f := range res.Facts {
			got[f.Key] = f.Fields["status"]
		}
		if got["k1"] != "done" || got["k2"] != "done" || got["k3"] != "keep" {
			t.Fatalf("unexpected statuses: %+v", got)
		}
	})

	t.Run("retract_own_fact_type", func(t *testing.T) {
		p, err := Compile([]byte(`
expert rule DropBad priority 10 per_fact {
	when {
		any item in facts.Item { item.bad == true }
	}
	then retract Item {
		key: item.key,
	}
}
`))
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		facts := []Fact{
			{Type: "Item", Key: "bad-1", Fields: map[string]any{"bad": true}},
			{Type: "Item", Key: "good-1", Fields: map[string]any{"bad": false}},
			{Type: "Item", Key: "bad-2", Fields: map[string]any{"bad": true}},
		}
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StopQuiescent {
			t.Fatalf("stop reason = %s, want quiescent", res.StopReason)
		}
		if len(res.Facts) != 1 || res.Facts[0].Key != "good-1" {
			t.Fatalf("expected only good-1 remaining, got %+v", res.Facts)
		}
	})

	t.Run("retract_all_own_facts", func(t *testing.T) {
		p, err := Compile([]byte(`
expert rule DropAllBad priority 10 per_fact {
	when {
		any item in facts.Item { item.bad == true }
	}
	then retract Item {
		key: item.key,
	}
}
`))
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		facts := []Fact{
			{Type: "Item", Key: "bad-1", Fields: map[string]any{"bad": true}},
		}
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StopQuiescent {
			t.Fatalf("stop reason = %s, want quiescent", res.StopReason)
		}
		if len(res.Facts) != 0 {
			t.Fatalf("expected all facts retracted, got %+v", res.Facts)
		}
	})

	t.Run("assert_own_fact_type", func(t *testing.T) {
		p, err := Compile([]byte(`
expert rule ExpandSeed priority 10 per_fact {
	when {
		any item in facts.Item { item.kind == "seed" }
	}
	then assert Item {
		key: "derived-" + item.key,
		kind: "derived",
	}
}
`))
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		facts := []Fact{
			{Type: "Item", Key: "a", Fields: map[string]any{"kind": "seed"}},
			{Type: "Item", Key: "b", Fields: map[string]any{"kind": "seed"}},
		}
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StopQuiescent {
			t.Fatalf("stop reason = %s, want quiescent", res.StopReason)
		}
		if len(res.Facts) != 4 {
			t.Fatalf("expected 4 facts (2 seed + 2 derived), got %+v", res.Facts)
		}
	})

	t.Run("modify_other_fact_type_checked_in_when", func(t *testing.T) {
		p, err := Compile([]byte(`
expert rule FlagOther priority 10 per_fact {
	when {
		any item in facts.Item { item.ok == true }
		and any m in facts.Marker { m.key == "m-" + item.key and m.flagged == false }
	}
	then modify Marker {
		key: "m-" + item.key
		set {
			flagged: true,
		}
	}
}
`))
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		facts := []Fact{
			{Type: "Item", Key: "1", Fields: map[string]any{"ok": true}},
			{Type: "Item", Key: "2", Fields: map[string]any{"ok": true}},
			{Type: "Marker", Key: "m-1", Fields: map[string]any{"flagged": false}},
			{Type: "Marker", Key: "m-2", Fields: map[string]any{"flagged": false}},
		}
		res, err := NewSession(p, nil, facts, Options{}).Run(context.Background())
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StopQuiescent {
			t.Fatalf("stop reason = %s, want quiescent", res.StopReason)
		}
		for _, f := range res.Facts {
			if f.Type == "Marker" && f.Fields["flagged"] != true {
				t.Fatalf("expected Marker %s flagged=true, got %+v", f.Key, f)
			}
		}
	})
}

func TestPerFactCrossFactEnvelopeWholeFactsAndFieldTypes(t *testing.T) {
	p, err := Compile([]byte(`
expert rule InspectAll per_fact {
	when {
		let shadow = facts
		any item in facts.Item {
			item.flag == true
			and item.qty == 3
			and any c in item.codes { c == 20 }
			and item.dec > 10 USD
			and item.dist > 500 m
			and "vip" in item.tags
			and item.meta.tier == "gold"
			and count(x.key for x in shadow.Item) >= 1
			and any cfg in shadow.Config { cfg.active == true }
			and item.__age_seconds >= 30
			and item.__round >= 0
			and input.enabled == true
		}
	}
	then emit Inspected {
		key: item.key,
		typ: item.type,
		round: item.__round,
		asserted_at: item.__asserted_at,
		age: item.__age_seconds,
		env_round: current_round,
		env_now: __now,
		nested: item.meta.tier,
		single_count: count(x.key for x in shadow.Item),
		list_count: count(x.key for x in facts.Item),
		other_count: count(c.key for c in facts.Config),
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	now := time.Unix(1_000, 0).UTC()
	price, err := dec.Parse("25.50", "USD")
	if err != nil {
		t.Fatalf("dec.Parse: %v", err)
	}
	facts := []Fact{
		{
			Type:       "Config",
			Key:        "cfg-1",
			AssertedAt: 900,
			Fields:     map[string]any{"active": true},
		},
		{
			Type:       "Item",
			Key:        "b",
			AssertedAt: 950,
			Fields: map[string]any{
				"flag":  true,
				"qty":   3,
				"codes": []int{10, 20, 30},
				"dec":   price,
				"dist": units.Quantity{Value: 2, Unit: "km"},
				"tags": []string{"vip", "fast"},
				"meta": map[string]any{"tier": "gold"},
			},
		},
		{
			Type:       "Item",
			Key:        "a",
			AssertedAt: 960,
			Fields: map[string]any{
				"flag":  true,
				"qty":   3,
				"codes": []int{10, 20, 30},
				"dec":   price,
				"dist": units.Quantity{Value: 1, Unit: "km"},
				"tags": []any{"vip"},
				"meta": map[string]any{"tier": "gold"},
			},
		},
		{
			Type:       "Item",
			Key:        "c-skip",
			AssertedAt: 990, // age 10 < 30
			Fields: map[string]any{
				"flag":  true,
				"qty":   3,
				"codes": []int{10, 20, 30},
				"dec":   price,
				"dist": units.Quantity{Value: 1, Unit: "km"},
				"tags": []string{"vip"},
				"meta": map[string]any{"tier": "gold"},
			},
		},
	}

	env := map[string]any{"input": map[string]any{"enabled": true}}
	res, err := NewSession(p, env, facts, Options{
		Now: func() time.Time { return now },
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Outcomes) != 2 {
		t.Fatalf("outcomes = %+v, activations = %+v, want 2", res.Outcomes, res.Activations)
	}
	if res.Outcomes[0].Params["key"] != "a" || res.Outcomes[1].Params["key"] != "b" {
		t.Fatalf("expected sorted keys a, b; got %+v", res.Outcomes)
	}
	first := res.Outcomes[0].Params
	if first["typ"] != "Item" ||
		first["age"] != float64(40) ||
		first["asserted_at"] != float64(960) ||
		first["env_now"] != float64(1000) ||
		first["env_round"] != float64(1) ||
		first["nested"] != "gold" ||
		first["single_count"] != float64(1) ||
		first["list_count"] != float64(1) ||
		first["other_count"] != float64(1) {
		t.Fatalf("unexpected params for a: %+v", first)
	}
}

func TestPerFactNumericIntegerErrorPropagation(t *testing.T) {
	p, err := Compile([]byte(`
expert rule Each per_fact {
	when { any f in facts.Item { f.n + 1 > 0 } }
	then emit Out { key: f.key }
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	facts := []Fact{
		{Type: "Item", Key: "a", Fields: map[string]any{"n": 1.0}},
		{Type: "Item", Key: "b", Fields: map[string]any{"n": 0.5}},
	}
	_, err = NewSession(p, nil, facts, Options{NumericProfile: vm.NumericInteger}).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "integer profile") || !strings.Contains(err.Error(), "Item/b") {
		t.Fatalf("expected integer profile error for Item/b, got %v", err)
	}

	res, err := NewSession(p, nil, facts, Options{NumericProfile: vm.NumericDefault}).Run(context.Background())
	if err != nil {
		t.Fatalf("default profile failed: %v", err)
	}
	if len(res.Outcomes) != 2 {
		t.Fatalf("expected 2 outcomes in default profile, got %+v", res.Outcomes)
	}
}

type plainTestDC struct {
	vals map[string]vm.Value
}

func (p plainTestDC) Get(key string) vm.Value {
	if v, ok := p.vals[key]; ok {
		return v
	}
	return vm.NullVal()
}

func TestSingleFactDataContextDirect(t *testing.T) {
	pool := vm.NewStringPool([]string{"facts.Item", "facts", "facts.Other", "input.x", "missing"})
	base := vm.DataFromMap(map[string]any{
		"input": map[string]any{"x": 42.0},
		"facts": map[string]any{
			"Item":  []any{map[string]any{"key": "old1"}, map[string]any{"key": "old2"}},
			"Other": []any{map[string]any{"key": "o1"}},
		},
	}, pool)

	ctx := newSingleFactDataContext(base, "Item", "facts.Item")
	f1 := map[string]any{"key": "f1"}
	ctx.setFact(f1)

	// SlotIndex / GetSlot
	listSlot, ok := ctx.SlotIndex("facts.Item")
	if !ok {
		t.Fatal("expected slot for facts.Item")
	}
	v, ok := ctx.GetSlot(listSlot)
	if !ok || v.Typ != vm.TypeList {
		t.Fatalf("GetSlot(facts.Item) = (%+v, %v)", v, ok)
	}
	items, _ := v.Any.([]any)
	if len(items) != 1 || items[0].(map[string]any)["key"] != "f1" {
		t.Fatalf("unexpected list items: %+v", items)
	}

	// Update in place and re-read same listVal / shadow
	f2 := map[string]any{"key": "f2"}
	ctx.setFact(f2)
	v2 := ctx.Get("facts.Item")
	items2, _ := v2.Any.([]any)
	if len(items2) != 1 || items2[0].(map[string]any)["key"] != "f2" {
		t.Fatalf("expected updated f2 in Get(facts.Item), got %+v", items2)
	}

	factsSlot, ok := ctx.SlotIndex("facts")
	if !ok {
		t.Fatal("expected slot for facts")
	}
	factsVal, ok := ctx.GetSlot(factsSlot)
	if !ok || factsVal.Typ != vm.TypeObject {
		t.Fatalf("GetSlot(facts) = (%+v, %v)", factsVal, ok)
	}
	shadow := factsVal.Any.(map[string]any)
	if len(shadow["Item"].([]any)) != 1 || shadow["Item"].([]any)[0].(map[string]any)["key"] != "f2" {
		t.Fatalf("shadow facts.Item mismatch: %+v", shadow)
	}
	if len(shadow["Other"].([]any)) != 1 {
		t.Fatalf("shadow facts.Other mismatch: %+v", shadow)
	}

	// Delegated slot and indexed lookup
	xSlot, ok := ctx.SlotIndex("input.x")
	if !ok {
		t.Fatal("expected slot for input.x")
	}
	xv, ok := ctx.GetSlot(xSlot)
	if !ok || xv.Num != 42.0 {
		t.Fatalf("GetSlot(input.x) = (%+v, %v), want 42", xv, ok)
	}
	if got := ctx.GetIndexed(2, "facts.Other"); got.Typ != vm.TypeList || len(got.Any.([]any)) != 1 {
		t.Fatalf("GetIndexed(facts.Other) = %+v", got)
	}

	// Non-slot wrapped DataContext
	plainCtx := newSingleFactDataContext(plainTestDC{vals: map[string]vm.Value{
		"input.x": vm.NumVal(7),
	}}, "Item", "facts.Item")
	plainCtx.setFact(f1)
	if _, ok := plainCtx.SlotIndex("input.x"); ok {
		t.Fatal("expected no slot for non-SlotDataContext")
	}
	if got := plainCtx.GetIndexed(0, "input.x"); got.Num != 7 {
		t.Fatalf("plainCtx.GetIndexed = %+v, want 7", got)
	}

	// Nil wrapped DataContext
	nilCtx := newSingleFactDataContext(nil, "Item", "facts.Item")
	nilCtx.setFact(f1)
	if got := nilCtx.Get("input.x"); !got.IsNull() {
		t.Fatalf("nilCtx.Get = %+v, want null", got)
	}
	if got := nilCtx.Get("facts"); got.Typ != vm.TypeObject {
		t.Fatalf("nilCtx.Get(facts) = %+v, want object", got)
	}
}

func TestPerFactFallbackWhenViewUnaligned(t *testing.T) {
	p := benchmarkPerFactProgram(t)
	facts := []Fact{
		{Type: "Item", Key: "b", Fields: map[string]any{"score": 95.0}},
		{Type: "Item", Key: "a", Fields: map[string]any{"score": 99.0}},
	}
	env := map[string]any{"input": map[string]any{"enabled": true}}
	s := NewSession(p, env, facts, Options{})
	s.prepareRun()
	s.initEvalState()
	// Leave s.dirtyFacts populated and s.factsView empty to exercise fallback path.
	rc := govern.NewRequestCache(s.program.segments, s.evalCtx)
	matches, err := s.evalPerFact(s.program.rules[0], s.program.ruleset.Rules[0], s.evaluator, s.dc, rc)
	if err != nil {
		t.Fatalf("evalPerFact fallback: %v", err)
	}
	if len(matches) != 2 || matches[0].Params["key"] != "a" || matches[1].Params["key"] != "b" {
		t.Fatalf("unexpected fallback matches: %+v", matches)
	}
}
