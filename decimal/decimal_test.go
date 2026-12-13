package decimal

import (
	"strings"
	"testing"
)

func TestZeroValueOpsDoNotPanic(t *testing.T) {
	var zero Value
	one := MustParse("1.50", "")

	if !zero.Equal(Value{}) {
		t.Fatal("zero value should equal zero value")
	}
	if got, err := zero.Add(one); err != nil || got.String() != "1.5" {
		t.Fatalf("zero.Add = %v, %v; want 1.5", got, err)
	}
	if got, err := one.Sub(zero); err != nil || got.String() != "1.5" {
		t.Fatalf("one.Sub(zero) = %v, %v; want 1.5", got, err)
	}
	if _, err := one.Div(zero, 10); err == nil {
		t.Fatal("expected division by zero error on zero-value divisor")
	}
	if _, err := one.Mod(zero); err == nil {
		t.Fatal("expected modulo by zero error on zero-value divisor")
	}
	if cmp, err := zero.Cmp(Value{}); err != nil || cmp != 0 {
		t.Fatalf("zero.Cmp(zero) = %d, %v; want 0", cmp, err)
	}
}

func TestParseRejectsBareDotsAndHugeScale(t *testing.T) {
	for _, bad := range []string{"", ".", "+.", "-.", "abc"} {
		if _, err := Parse(bad, "USD"); err == nil {
			t.Fatalf("Parse(%q) unexpectedly succeeded", bad)
		}
	}
	tooLong := "1." + strings.Repeat("0", maxDecimalScale+1)
	if _, err := Parse(tooLong, ""); err == nil {
		t.Fatal("expected error when scale exceeds limit")
	}
}

func TestDivPreservesIntegerDigitsAndSignSymmetry(t *testing.T) {
	one := MustParse("1", "")
	tiny := MustParse("0.000000000003", "")
	q, err := one.Div(tiny, 10)
	if err != nil {
		t.Fatalf("Div failed: %v", err)
	}
	want := "333333333333.3333333333"
	if q.Text() != want {
		t.Fatalf("1 / 3e-12 = %q, want %q", q.Text(), want)
	}

	negOne := MustParse("-1", "")
	negThree := MustParse("-3", "")
	posOne := MustParse("1", "")
	posThree := MustParse("3", "")
	qNeg, err := negOne.Div(negThree, 10)
	if err != nil {
		t.Fatal(err)
	}
	qPos, err := posOne.Div(posThree, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !qNeg.Equal(qPos) {
		t.Fatalf("(-1)/(-3) = %q != 1/3 = %q", qNeg.Text(), qPos.Text())
	}
}
