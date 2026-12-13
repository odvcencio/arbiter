package format

import (
	"bytes"
	"testing"
)

func FuzzFormatIdempotent(f *testing.F) {
	f.Add([]byte(``))
	f.Add([]byte(`# Header comment
rule FraudCheck priority 1 {
	when { order.total >= 1000 && user.country != "US" }
	then Flag { reason: "high_value", score: 90 }
}
`))
	f.Add([]byte(`tag "checkout"
const MAX_TOTAL = 500
input from proto "order.proto" message "Order"
input from go "github.com/acme/orders" type "Order"

segment vip_user {
	user.tier == "vip"
}

rule VipDiscount tags "checkout" {
	when segment vip_user {
		order.total > MAX_TOTAL
	}
	then ApplyDiscount {
		pct: 15,
	}
}
`))
	f.Add([]byte(`// Feature flags and strategies
flag new_checkout type boolean default false {
	when { country == "US" }
		then true
	when { beta == true }
		then true
}

outcome CheckoutFlow {
	lane: string
}

strategy checkout_flow returns CheckoutFlow {
	when { vip == true }
		then FastTrack { lane: "fast" }
	else Standard { lane: "std" }
}
`))
	f.Add([]byte(`fact Reading {
	temp: number
}

outcome Alert {
	sensor: string
}

// Continuous expert rule
expert rule HighTemp per_fact {
	when {
		any r in facts.Reading {
			r.temp >= 80
		}
	}
	then emit Alert {
		sensor: r.key,
	}
}

arbiter monitor {
	poll 5s
	source mem://readings
	on Alert slack #ops
}
`))
	f.Add([]byte("table t {\nheight: number|bitrate: string\n1080|\"6500k\"\n720|\"3800k\"\n}\r\n"))
	f.Add([]byte(`template HighRisk(score, cap) = score >= cap`))
	f.Add([]byte(`{{{unbalanced } ] ) // trailing comment`))

	f.Fuzz(func(t *testing.T, src []byte) {
		out1 := Format(src)
		out2 := Format(out1)
		if !bytes.Equal(out2, out1) {
			t.Fatalf("Format is not idempotent:\nsrc:\n%q\nout1:\n%q\nout2:\n%q", src, out1, out2)
		}
	})
}
