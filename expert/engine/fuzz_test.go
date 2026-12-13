package engine

import (
	"context"
	"testing"
)

func FuzzUnmarshalProgram(f *testing.F) {
	prog, err := Compile([]byte(`
fact Reading {
	temp: number
}

outcome Alert {
	sensor: string
}

segment hot {
	input.enabled == true
}

expert rule SeedFact {
	when segment hot { input.seed == true }
	then assert Reading {
		key: "s1",
		temp: 95,
	}
}

expert rule HighTemp per_fact {
	when {
		any r in facts.Reading { r.temp >= 80 }
	}
	then emit Alert {
		sensor: r.key,
	}
}
`))
	if err != nil {
		f.Fatalf("compile seed program: %v", err)
	}
	seed, err := prog.MarshalBinary()
	if err != nil {
		f.Fatalf("marshal seed program: %v", err)
	}
	f.Add(seed)

	// Truncated variants of a real binary program.
	if len(seed) > 10 {
		f.Add(seed[:len(seed)/2])
		f.Add(seed[:9])
		f.Add(seed[:5])
	}

	// Corrupted variants.
	corrupted := append([]byte(nil), seed...)
	if len(corrupted) > 12 {
		corrupted[12] ^= 0xff
		f.Add(corrupted)
	}
	badVer := append([]byte(nil), seed...)
	if len(badVer) > 4 {
		badVer[4] = 99
		f.Add(badVer)
	}

	// Empty program encoded via MarshalBinary.
	emptyProg, err := Compile([]byte(``))
	if err != nil {
		f.Fatalf("compile empty program: %v", err)
	}
	emptySeed, err := emptyProg.MarshalBinary()
	if err != nil {
		f.Fatalf("marshal empty program: %v", err)
	}
	f.Add(emptySeed)

	f.Add([]byte{})
	f.Add([]byte("ARXP"))
	f.Add([]byte("ARXP\x02\x00\x00\x00\x00"))

	f.Fuzz(func(t *testing.T, data []byte) {
		decoded, err := UnmarshalProgram(data)
		if err != nil || decoded == nil {
			return
		}
		sess := NewSession(decoded, nil, nil, Options{
			MaxRounds:    4,
			MaxMutations: 16,
		})
		_, _ = sess.Run(context.Background())
	})
}
