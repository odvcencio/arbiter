package parseutil

import "testing"

func TestParseIntStrict(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"42", 42, true},
		{"-10", -10, true},
		{" +7 ", 7, true},
		{"1.5", 0, false},
		{"1e3", 0, false},
		{"abc", 0, false},
	} {
		got, err := ParseIntStrict(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("ParseIntStrict(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("ParseIntStrict(%q) succeeded (%d), want error", tc.in, got)
		}
	}
}

func TestParsePercentBps(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want uint16
		ok   bool
	}{
		{"25", 2500, true},
		{"0.25", 25, true},
		{"100", 10000, true},
		{"NaN", 0, false},
		{"Inf", 0, false},
		{"-1", 0, false},
		{"101", 0, false},
		{"1e999", 0, false},
		{"bad", 0, false},
	} {
		got, err := ParsePercentBps(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("ParsePercentBps(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("ParsePercentBps(%q) succeeded (%d), want error", tc.in, got)
		}
	}
}
