package explain

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
)

// numberRE matches integer or decimal digit runs (no scientific notation).
// Signs and units ($ m Mi %) are left outside so "200m" and "$24.82" yield "200" and "24.82".
var numberRE = regexp.MustCompile(`\d+(?:\.\d+)?`)

// extractNumbers returns every numeric token in s, in order of appearance.
func extractNumbers(s string) []string {
	return numberRE.FindAllString(s, -1)
}

// NumbersOK reports whether every number in output also appears as a JSON *value*
// in input (object keys are ignored so field names like CPUP99Milli cannot mint "99").
// Numbers inside JSON string values (e.g. reason lines) are included.
func NumbersOK(input, output string) bool {
	allowed, err := numbersFromJSON(input)
	if err != nil {
		// Non-JSON input: fall back to raw tokens so simple table fixtures still work.
		allowed = map[string]struct{}{}
		for _, n := range extractNumbers(input) {
			allowed[n] = struct{}{}
		}
	}
	for _, n := range extractNumbers(output) {
		if _, ok := allowed[n]; !ok {
			return false
		}
	}
	return true
}

func numbersFromJSON(input string) (map[string]struct{}, error) {
	var v any
	if err := json.Unmarshal([]byte(input), &v); err != nil {
		return nil, err
	}
	out := map[string]struct{}{}
	collectJSONNumbers(v, out)
	return out, nil
}

func collectJSONNumbers(v any, dst map[string]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for _, child := range x {
			collectJSONNumbers(child, dst)
		}
	case []any:
		for _, child := range x {
			collectJSONNumbers(child, dst)
		}
	case float64:
		dst[formatJSONNumber(x)] = struct{}{}
	case string:
		for _, n := range extractNumbers(x) {
			dst[n] = struct{}{}
		}
	}
}

func formatJSONNumber(f float64) string {
	if !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}
