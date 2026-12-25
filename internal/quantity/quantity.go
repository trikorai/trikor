// Package quantity parses Kubernetes resource quantities read from repository files, which are
// untrusted input. resource.ParseQuantity does big-number arithmetic proportional to a decimal
// exponent, so a value like "10E0001000000007000" (found by fuzzing) hangs it; Parse rejects such
// values first. Real quantities are short with small exponents.
package quantity

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	maxLen      = 64
	maxExponent = 100
)

// Parse is resource.ParseQuantity with bounds on length and decimal exponent.
func Parse(s string) (resource.Quantity, error) {
	if len(s) > maxLen {
		return resource.Quantity{}, fmt.Errorf("quantity %.20q…: longer than %d characters", s, maxLen)
	}
	if i := strings.LastIndexAny(s, "eE"); i >= 0 && i+1 < len(s) && s[i+1] != 'i' {
		exp, err := strconv.Atoi(s[i+1:])
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return resource.Quantity{}, fmt.Errorf("quantity %q: exponent out of range", s)
		}
	}
	return resource.ParseQuantity(s)
}
