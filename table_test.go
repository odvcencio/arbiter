package arbiter

import (
	"strings"
	"testing"
)

func TestTableRejectsDuplicateColumns(t *testing.T) {
	const src = `
table options {
    score: number | score: number
    9             | 21
}
rule R { when { true } then Out {
    let row = lookup options where score > 10
    value: row.score
} }
`
	if _, err := Compile([]byte(src)); err == nil || !strings.Contains(err.Error(), `table options: duplicate column "score"`) {
		t.Fatalf("Compile = %v, want a duplicate column error", err)
	}
}

func TestTableLookupEndToEnd(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}

rule Transcode {
    when { job.height >= 480 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height desc else { height: 0, bitrate: "800k" }
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// height=900 -> should match 720 row (height<=900, sorted desc, first is 720)
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 900.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "3800k" {
		t.Fatalf("expected bitrate=3800k, got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupExact(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}

rule Transcode {
    when { job.height >= 480 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height desc
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// height=1080 -> should match 1080 exactly
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 1080.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "6500k" {
		t.Fatalf("expected bitrate=6500k, got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupElse(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}

rule Transcode {
    when { job.height >= 100 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height desc else { height: 0, bitrate: "800k" }
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// height=100 -> no row matches (all heights > 100) -> else row
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 100.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "800k" {
		t.Fatalf("expected bitrate=800k from else, got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupNullWithoutElse(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}

rule Transcode {
    when { job.height >= 100 }
    then Profile {
        let row = lookup ladder where height > 9999 else { height: 0, bitrate: "fallback" }
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// No match -> else row is used
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 500.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "fallback" {
		t.Fatalf("expected bitrate=fallback from else, got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupNullFieldAccess(t *testing.T) {
	// When lookup returns null (no else), field access on null returns null.
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
}

rule Transcode {
    when { job.height >= 100 }
    then Profile {
        let row = lookup ladder where height > 9999
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// No match, no else -> null in locals -> row.bitrate resolves to null
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 500.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != nil {
		t.Fatalf("expected bitrate=nil for null row, got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupNoWhere(t *testing.T) {
	// Lookup without where clause returns the first row.
	src := []byte(`
table presets {
    name: string | value: number
    "default" | 42
    "other" | 99
}

rule GetPreset {
    when { input.ok == true }
    then Result {
        let row = lookup presets
        value: row.value,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dc := DataFromMap(map[string]any{"input": map[string]any{"ok": true}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["value"] != 42.0 {
		t.Fatalf("expected value=42, got %v", matched[0].Params["value"])
	}
}

func TestTableLookupSortAsc(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
    480 | "1200k"
}

rule Transcode {
    when { job.height >= 480 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height asc
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// height=900, asc sort -> first match is 480
	dc := DataFromMap(map[string]any{"job": map[string]any{"height": 900.0}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["bitrate"] != "1200k" {
		t.Fatalf("expected bitrate=1200k (asc), got %v", matched[0].Params["bitrate"])
	}
}

func TestTableLookupTwoColumnKey(t *testing.T) {
	src := []byte(`
table pricing {
    region: string | tier: string | rate: number
    "US" | "basic" | 9.99
    "US" | "pro" | 19.99
    "EU" | "basic" | 8.99
    "EU" | "pro" | 17.99
}

rule Price {
    when { order.region != "" }
    then ApplyRate {
        let row = lookup pricing where region == order.region and tier == order.tier
        rate: row.rate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dc := DataFromMap(map[string]any{"order": map[string]any{"region": "EU", "tier": "pro"}}, prog)
	matched, err := Eval(prog, dc)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matched))
	}
	if matched[0].Params["rate"] != 17.99 {
		t.Fatalf("expected rate=17.99, got %v", matched[0].Params["rate"])
	}
}

func TestTableRejectsColumnTypeMismatch(t *testing.T) {
	src := []byte(`
table t {
    x: number
    "not_a_number"
}

rule R {
    when { true }
    then Out {}
}
`)
	_, err := Compile(src)
	if err == nil {
		t.Fatal("expected error for column type mismatch, got nil")
	}
	if !strings.Contains(err.Error(), "type mismatch") && !strings.Contains(err.Error(), "expects number") && !strings.Contains(err.Error(), "column") {
		t.Fatalf("expected descriptive type error, got: %v", err)
	}
}

func TestTableLookupWithoutElseWarns(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
    720 | "3800k"
}

rule Transcode {
    when { job.height >= 480 }
    then Profile {
        let row = lookup ladder where height <= job.height order by height desc
        bitrate: row.bitrate,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	found := false
	for _, w := range prog.Warnings {
		if strings.Contains(w.Message, "else") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected warning about missing else, got warnings: %v", prog.Warnings)
	}
}

func TestTableColumnShadowsInputWarns(t *testing.T) {
	src := []byte(`
input {
    job: {
        height: number
    }
}

table ladder {
    job: string
    "engineer"
    "manager"
}

rule R {
    when { true }
    then Out {}
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	found := false
	for _, w := range prog.Warnings {
		if strings.Contains(w.Message, "shadows") && strings.Contains(w.Message, "job") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected shadow warning for column 'job', got warnings: %v", prog.Warnings)
	}
}

func TestTableLookupRejectsUnknownTable(t *testing.T) {
	src := []byte(`
rule R {
    when { true }
    then Out {
        let row = lookup nonexistent where x > 0
        val: row.val,
    }
}
`)
	_, err := Compile(src)
	if err == nil {
		t.Fatal("expected error for unknown table, got nil")
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("expected error mentioning table name, got: %v", err)
	}
}

func TestTableLookupRejectsUnknownSortColumn(t *testing.T) {
	src := []byte(`
table ladder {
    height: number | bitrate: string
    1080 | "6500k"
}

rule Transcode {
    when { true }
    then Profile {
        let row = lookup ladder where height > 0 order by nonexistent_col desc
        bitrate: row.bitrate,
    }
}
`)
	_, err := Compile(src)
	if err == nil {
		t.Fatal("expected error for unknown sort column, got nil")
	}
	if !strings.Contains(err.Error(), "nonexistent_col") {
		t.Fatalf("expected error mentioning column name, got: %v", err)
	}
}

func TestTableDecimalColumnAndStrategyExpertLookup(t *testing.T) {
	src := []byte(`
table fee_tiers {
    tier: string | fee: decimal<currency>
    "gold"       | 1.25 USD
    "silver"     | 2.50 USD
}

outcome FeeQuote {
    fee: decimal<currency>
}

expert rule PickFee {
    when {
        let row = lookup fee_tiers where tier == account.tier else { tier: "base", fee: 5.00 USD }
        row.fee < 2.00 USD
    }
    then emit FeeQuote {
        fee: row.fee,
    }
}

rule BestFee {
    when { true }
    then Fee {
        let row = lookup fee_tiers where fee >= 1.00 USD order by fee asc
        fee: row.fee,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	matched, err := Eval(prog, DataFromMap(nil, prog))
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 1 || matched[0].Params["fee"] == nil {
		t.Fatalf("expected decimal fee from table lookup, got %+v", matched)
	}
}

func TestTableIndexedEqualityAndOrderBy(t *testing.T) {
	src := []byte(`
table rates {
    region: string | tier: number | enabled: bool | rate: decimal<currency>
    "us"           | 2            | true          | 2.50 USD
    "us"           | 1            | true          | 1.25 USD
    "eu"           | 1            | false         | 3.00 USD
}

rule ByRegionAsc {
    when { true }
    then Out {
        let row = lookup rates where region == req.region order by tier asc else { tier: 0, rate: 9.99 USD }
        tier: row.tier,
        rate: row.rate,
    }
}

rule ByRegionDesc {
    when { true }
    then Out {
        let row = lookup rates where region == req.region order by tier desc else { tier: 0, rate: 9.99 USD }
        tier: row.tier,
    }
}

rule ByBoolCol {
    when { true }
    then Out {
        let row = lookup rates where enabled == false else { region: "none" }
        region: row.region,
    }
}

rule ByDecimalCol {
    when { true }
    then Out {
        let row = lookup rates where rate == 1.25 USD else { tier: 0 }
        tier: row.tier,
    }
}

rule ComplexWhereFallback {
    when { true }
    then Out {
        let row = lookup rates where region == req.region and tier > 1 else { tier: 0 }
        tier: row.tier,
    }
}
`)
	prog, err := Compile(src)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	matched, err := Eval(prog, DataFromMap(map[string]any{"req": map[string]any{"region": "us"}}, prog))
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(matched) != 5 {
		t.Fatalf("expected 5 matched rules, got %d", len(matched))
	}
	if matched[0].Params["tier"] != float64(1) {
		t.Fatalf("ByRegionAsc tier = %v, want 1", matched[0].Params["tier"])
	}
	if matched[1].Params["tier"] != float64(2) {
		t.Fatalf("ByRegionDesc tier = %v, want 2", matched[1].Params["tier"])
	}
	if matched[2].Params["region"] != "eu" {
		t.Fatalf("ByBoolCol region = %v, want eu", matched[2].Params["region"])
	}
	if matched[3].Params["tier"] != float64(1) {
		t.Fatalf("ByDecimalCol tier = %v, want 1", matched[3].Params["tier"])
	}
	if matched[4].Params["tier"] != float64(2) {
		t.Fatalf("ComplexWhereFallback tier = %v, want 2", matched[4].Params["tier"])
	}

	// Verify miss falls back to else row cleanly.
	missed, err := Eval(prog, DataFromMap(map[string]any{"req": map[string]any{"region": "jp"}}, prog))
	if err != nil {
		t.Fatalf("Eval miss: %v", err)
	}
	if missed[0].Params["tier"] != float64(0) {
		t.Fatalf("miss fallback tier = %v, want 0", missed[0].Params["tier"])
	}
}

func BenchmarkTableLookup100Rows(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("table rules_tbl {\n    code: string | weight: number\n")
	for i := 0; i < 100; i++ {
		sb.WriteString("    \"k")
		sb.WriteByte('0' + byte(i/10))
		sb.WriteByte('0' + byte(i%10))
		sb.WriteString("\" | ")
		sb.WriteByte('0' + byte(i/10))
		sb.WriteByte('0' + byte(i%10))
		sb.WriteByte('\n')
	}
	sb.WriteString("}\nrule LookupCode {\n    when {\n        let row = lookup rules_tbl where code == req.code\n        row.weight >= 90\n    }\n    then Hit { weight: row.weight }\n}\n")
	prog, err := Compile([]byte(sb.String()))
	if err != nil {
		b.Fatalf("Compile: %v", err)
	}
	dc := DataFromMap(map[string]any{"req": map[string]any{"code": "k95"}}, prog)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := Eval(prog, dc)
		if err != nil || len(res) != 1 {
			b.Fatalf("Eval: len=%d err=%v", len(res), err)
		}
	}
}
