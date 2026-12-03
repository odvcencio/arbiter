package compiler_test

import (
	"reflect"
	"strings"
	"testing"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/ir"
)

func TestCompileIRDirect(t *testing.T) {
	parsed, err := arbiter.ParseSource([]byte(`
const MIN_AGE = 18

rule AgeCheck {
    when {
        let floor = MIN_AGE
        user.age >= floor
    }
    then Approve {
        reason: "adult"
    }
}
`))
	if err != nil {
		t.Fatalf("ParseSource: %v", err)
	}

	program, err := ir.Lower(parsed.Root, parsed.Source, parsed.Lang)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}

	rs, err := compiler.CompileIR(program)
	if err != nil {
		t.Fatalf("CompileIR: %v", err)
	}

	if len(rs.Rules) != 1 {
		t.Fatalf("len(Rules) = %d, want 1", len(rs.Rules))
	}
	rh := rs.Rules[0]
	if rh.ConditionLen == 0 {
		t.Fatal("condition bytecode is empty")
	}

	ops := decodeOps(rs.Instructions[rh.ConditionOff : rh.ConditionOff+rh.ConditionLen])
	var (
		hasSetLocal bool
		hasLoadVar  bool
		hasGte      bool
	)
	for _, op := range ops {
		if op == compiler.OpSetLocal {
			hasSetLocal = true
		}
		if op == compiler.OpLoadVar {
			hasLoadVar = true
		}
		if op == compiler.OpGte {
			hasGte = true
		}
	}
	if !hasSetLocal {
		t.Fatal("expected let binding to emit OpSetLocal")
	}
	if !hasLoadVar {
		t.Fatal("expected variable/local loads to emit OpLoadVar")
	}
	if !hasGte {
		t.Fatal("expected comparison to emit OpGte")
	}
}

func TestCompiledListsRequireConstantValues(t *testing.T) {
	for _, src := range []string{
		`rule R { when { score in [limit] } then Out {} }`,
		`rule R { when { true } then Out { values: [score, 1+2, []] } }`,
		`rule R { when { let cap = score
                         true } then Out { values: [[cap]] } }`,
	} {
		if _, err := arbiter.Compile([]byte(src)); err == nil || !strings.Contains(err.Error(), "must resolve to compile-time constants") {
			t.Errorf("Compile(%q) = %v, want a constant-value diagnostic", src, err)
		}
	}
}

func TestCompiledListsPreserveEmptyNestedAndFoldedValues(t *testing.T) {
	program, err := arbiter.Compile([]byte(`
const LIMIT = 4
rule R { when { true } then Out { values: [[], [LIMIT, 1+2, null]] } }
`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := arbiter.Eval(program, arbiter.DataFromMap(nil, program))
	if err != nil || len(got) != 1 {
		t.Fatalf("Eval = %v, %v", got, err)
	}
	want := []any{[]any{}, []any{float64(4), float64(3), nil}}
	if !reflect.DeepEqual(got[0].Params["values"], want) {
		t.Fatalf("values = %#v, want %#v", got[0].Params["values"], want)
	}
}
