package prom

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// matcher is one PromQL label matcher: name, operator, double-quoted value (escapes allowed).
var matcher = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*("(?:[^"\\]|\\.)*")\s*$`)

// ParseSelector validates extra label matchers, e.g. `cluster="prod-1"` or
// `cluster="prod-1", env!="dev"`, and returns them normalized (no spaces). Only label matchers
// are accepted, not PromQL: the string is added inside every series selector trikor sends.
func ParseSelector(s string) (string, error) {
	if strings.TrimSpace(s) == "" {
		return "", nil
	}
	var out []string
	for _, part := range splitMatchers(s) {
		m := matcher.FindStringSubmatch(part)
		if m == nil {
			return "", fmt.Errorf("prometheus.selector: %q is not a label matcher like cluster=\"prod-1\"", strings.TrimSpace(part))
		}
		if m[1] == "__name__" {
			return "", fmt.Errorf("prometheus.selector: __name__ cannot be matched (it would change which metrics are read)")
		}
		out = append(out, m[1]+m[2]+m[3])
	}
	return strings.Join(out, ","), nil
}

// splitMatchers splits on commas outside double-quoted strings.
func splitMatchers(s string) []string {
	var parts []string
	var cur strings.Builder
	inStr, esc := false, false
	for _, r := range s {
		switch {
		case esc:
			esc = false
		case inStr && r == '\\':
			esc = true
		case r == '"':
			inStr = !inStr
		case r == ',' && !inStr:
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	return append(parts, cur.String())
}

// WithSelector adds sel (from ParseSelector) to every series selector of every query, so a
// Prometheus that holds several clusters (Mimir, Thanos, Grafana Cloud) is read for one only.
// An empty sel returns q unchanged.
func WithSelector(q Querier, sel string) Querier {
	if sel == "" {
		return q
	}
	return selectorQuerier{q: q, sel: sel}
}

type selectorQuerier struct {
	q   Querier
	sel string
}

func (s selectorQuerier) Query(ctx context.Context, query string, ts time.Time) ([]Sample, error) {
	return s.q.Query(ctx, insertSelector(query, s.sel), ts)
}

// insertSelector writes sel first inside each "{" outside a string literal. trikor's queries put
// a selector on every metric (TestEveryMetricHasASelector).
func insertSelector(q, sel string) string {
	var b strings.Builder
	var quote rune
	esc := false
	rs := []rune(q)
	for i, r := range rs {
		b.WriteRune(r)
		switch {
		case esc:
			esc = false
		case quote != 0 && r == '\\':
			esc = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'' || r == '`':
			quote = r
		case r == '{':
			b.WriteString(sel)
			if rest := strings.TrimSpace(string(rs[i+1:])); !strings.HasPrefix(rest, "}") {
				b.WriteByte(',')
			}
		}
	}
	return b.String()
}
