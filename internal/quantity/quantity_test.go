package quantity

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	tests := []struct {
		in      string
		milli   int64 // checked when ok
		wantErr bool
	}{
		{in: "500m", milli: 500},
		{in: "1", milli: 1000},
		{in: "1.5", milli: 1500},
		{in: "64Mi", milli: 64 << 20 * 1000},
		{in: "1e3", milli: 1000 * 1000},
		{in: "1E2", milli: 100 * 1000},
		{in: "2e-3", milli: 2},
		{in: "1Ei", milli: 0},                      // binary exa suffix, not an exponent: parses (too big for milli; not checked)
		{in: "10E0001000000007000", wantErr: true}, // found by fuzzing: hangs resource.ParseQuantity
		{in: "1e101", wantErr: true},
		{in: "1e-101", wantErr: true},
		{in: "1" + strings.Repeat("0", 70), wantErr: true},
		{in: "abc", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			start := time.Now()
			q, err := Parse(tt.in)
			if d := time.Since(start); d > time.Second {
				t.Fatalf("took %v", d)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Parse(%q) = %v, want error", tt.in, q.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.milli != 0 && q.MilliValue() != tt.milli {
				t.Errorf("MilliValue = %d, want %d", q.MilliValue(), tt.milli)
			}
		})
	}
}
