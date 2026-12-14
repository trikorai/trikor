package explain

import (
	"testing"
)

func TestNumbersOK(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		output string
		ok     bool
	}{
		{
			name:   "exact numbers from JSON",
			input:  `[{"MonthlySavings":24.82,"Containers":[{"Usage":{"CPUP95Milli":200},"Reasons":["cpu: p95 200m"]}]}]`,
			output: "Save $24.82/mo; p95 CPU was 200m.",
			ok:     true,
		},
		{
			name:   "subset is fine",
			input:  `{"a":100,"b":50,"c":12.5}`,
			output: "Reduced from 100 to 50.",
			ok:     true,
		},
		{
			name:   "invented integer rejected",
			input:  `{"saving":24.82,"cpu":200}`,
			output: "Save about $30/mo with headroom 15%.",
			ok:     false,
		},
		{
			name:   "invented decimal rejected",
			input:  `{"saving":24}`,
			output: "Estimated saving $24.50/month.",
			ok:     false,
		},
		{
			name:   "empty output ok",
			input:  `{"n":1}`,
			output: "",
			ok:     true,
		},
		{
			name:   "no numbers in either",
			input:  `{"name":"checkout"}`,
			output: "Rightsizing looks safe.",
			ok:     true,
		},
		{
			name:   "same digit string from different fields",
			input:  `{"cpu":500,"mem":500}`,
			output: "Both CPU and memory land at 500.",
			ok:     true,
		},
		{
			name:   "leading zeros still match digit form present",
			input:  `{"v":"007"}`,
			output: "code 007",
			ok:     true,
		},
		{
			name:   "percent and dollar signs stripped to digits",
			input:  `{"headroom":0.15,"saving":412}`,
			output: "Apply 0.15 headroom; save $412.",
			ok:     true,
		},
		{
			name:   "JSON field names do not authorize their digits",
			input:  `{"CPUP99Milli":0,"CPUP95Milli":200}`,
			output: "p99 was 99 with p95 of 200.",
			ok:     false,
		},
		{
			name:   "numbers inside JSON string values are allowed",
			input:  `{"Reasons":["cpu: p95 200m"]}`,
			output: "p95 was 200m.",
			ok:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NumbersOK(tt.input, tt.output); got != tt.ok {
				t.Fatalf("NumbersOK() = %v, want %v\ninput numbers: %v\noutput numbers: %v",
					got, tt.ok, extractNumbers(tt.input), extractNumbers(tt.output))
			}
		})
	}
}

func TestExtractNumbers(t *testing.T) {
	got := extractNumbers("cpu 500m → 230m, save $24.82 (15%)")
	want := []string{"500", "230", "24.82", "15"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
