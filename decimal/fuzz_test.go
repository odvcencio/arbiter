package decimal

import (
	"strings"
	"testing"
)

func FuzzDecimalParseAndOps(f *testing.F) {
	seeds := []struct {
		aText     string
		aUnit     string
		bText     string
		bUnit     string
		precision int32
	}{
		{"0", "", "1", "", 10},
		{"-0.00", "", "0.000000000003", "", 10},
		{"1", "USD", "0.000000000003", "", 10},
		{".", "", "-.", "", 10},
		{"+.", "USD", "-", "USD", 0},
		{"", "", "+", "", -5},
		{"-123.4500", "USD", "67.89", "USD", 6},
		{"999999999999999999999999999999.123456789", "", "0.000000001", "", 12},
		{"1." + strings.Repeat("0", maxDecimalScale), "", "1", "", 10},
		{"1." + strings.Repeat("0", maxDecimalScale+1), "", "1", "", 10},
		{"1." + strings.Repeat("9", maxDecimalScale), "", "0." + strings.Repeat("0", maxDecimalScale-1) + "1", "", 10},
		{"0." + strings.Repeat("0", maxDecimalScale-1) + "1", "", "0." + strings.Repeat("0", maxDecimalScale-1) + "1", "", 1001},
		{"100", "ms", "3", "s", 4},
	}
	for _, s := range seeds {
		f.Add(s.aText, s.aUnit, s.bText, s.bUnit, s.precision)
	}

	f.Fuzz(func(t *testing.T, aText, aUnit, bText, bUnit string, precision int32) {
		a, errA := Parse(aText, aUnit)
		if errA == nil {
			if a.Scale() < 0 || a.Scale() > maxDecimalScale {
				t.Fatalf("Parse(%q, %q) produced invalid scale %d", aText, aUnit, a.Scale())
			}
			_ = a.String()
		}

		b, errB := Parse(bText, bUnit)
		if errB == nil {
			if b.Scale() < 0 || b.Scale() > maxDecimalScale {
				t.Fatalf("Parse(%q, %q) produced invalid scale %d", bText, bUnit, b.Scale())
			}
			_ = b.String()
		}

		if errA != nil || errB != nil {
			return
		}

		if res, err := a.Add(b); err == nil {
			if res.Scale() < 0 || res.Scale() > maxDecimalScale {
				t.Fatalf("Add(%v, %v) scale = %d", a, b, res.Scale())
			}
			_ = res.String()
		}
		if res, err := a.Sub(b); err == nil {
			if res.Scale() < 0 || res.Scale() > maxDecimalScale {
				t.Fatalf("Sub(%v, %v) scale = %d", a, b, res.Scale())
			}
			_ = res.String()
		}
		if res, err := a.Mul(b); err == nil {
			if res.Scale() < 0 || res.Scale() > maxDecimalScale {
				t.Fatalf("Mul(%v, %v) scale = %d", a, b, res.Scale())
			}
			_ = res.String()
		}
		if res, err := a.Div(b, precision); err == nil {
			if res.Scale() < 0 || res.Scale() > maxDecimalScale {
				t.Fatalf("Div(%v, %v, %d) scale = %d", a, b, precision, res.Scale())
			}
			_ = res.String()
		}
		if res, err := a.Mod(b); err == nil {
			if res.Scale() < 0 || res.Scale() > maxDecimalScale {
				t.Fatalf("Mod(%v, %v) scale = %d", a, b, res.Scale())
			}
			_ = res.String()
		}
		_, _ = a.Cmp(b)
		_ = a.Equal(b)
		_ = a.String()
		_ = b.String()
	})
}
