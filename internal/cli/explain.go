package cli

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"strings"
	"text/tabwriter"

	"github.com/trikorai/trikor/internal/domain"
)

// explainRows maps a reason's prefix to the row it explains. The text is the recommender's own,
// shown verbatim after the prefix: this view never adds or rewrites a number.
var explainRows = []struct{ prefix, row string }{
	{"cpu request:", "CPU request"},
	{"cpu limit:", "CPU limit"},
	{"cpu:", "CPU request"},
	{"memory request:", "Memory request"},
	{"memory limit:", "Memory limit"},
	{"memory:", "Memory request"},
}

// renderExplain is the terminal view (-o explain): per workload a one-line summary, then per
// container each value next to the reasons for it, in plain text (no Markdown).
func renderExplain(out io.Writer, shown, skipped []domain.Recommendation) error {
	var b bytes.Buffer
	if len(shown) == 0 {
		b.WriteString("No recommendations meet the confidence and saving thresholds.\n")
	}
	for _, r := range shown {
		fmt.Fprintf(&b, "%s/%s · %s · confidence %s · %s\n", r.Workload.Namespace, r.Workload.Name, r.Workload.Kind, r.Confidence, savingPhrase(r.MonthlySavings))
		if r.QoSChange != "" {
			fmt.Fprintf(&b, "  ⚠ QoS class: %s\n", r.QoSChange)
		}
		if len(r.ConfidenceReasons) > 0 {
			fmt.Fprintf(&b, "  confidence %s: %s\n", r.Confidence, strings.Join(r.ConfidenceReasons, "; "))
		}
		if r.ReportOnly != "" {
			fmt.Fprintf(&b, "  report only (no PR): %s\n", r.ReportOnly)
		}
		for _, c := range r.Containers {
			writeExplainContainer(&b, c)
		}
		b.WriteString("\n")
	}
	if len(shown) > 0 {
		noun := "recommendations"
		if len(shown) == 1 {
			noun = "recommendation"
		}
		fmt.Fprintf(&b, "%d %s · estimate: %s (requests × price; not a bill)\n", len(shown), noun, savingPhrase(totalSavings(shown)))
	}
	writeSkipped(&b, skipped)
	return writeOut(out, b.Bytes())
}

func writeExplainContainer(b *bytes.Buffer, c domain.ContainerRec) {
	byRow := map[string][]string{}
	var notes []string
	for _, reason := range c.Reasons {
		row, text := "", reason
		for _, m := range explainRows {
			if rest, ok := strings.CutPrefix(reason, m.prefix); ok {
				row, text = m.row, strings.TrimSpace(rest)
				break
			}
		}
		if row == "" {
			notes = append(notes, reason)
			continue
		}
		byRow[row] = append(byRow[row], text)
	}
	fmt.Fprintf(b, "\n  %s\n", c.Container)
	var rows bytes.Buffer
	tw := tabwriter.NewWriter(&rows, 0, 0, 2, ' ', 0)
	for _, row := range []struct {
		name     string
		cur, pro int64
		format   func(int64) string
	}{
		{"CPU request", c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, milli},
		{"CPU limit", c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, milli},
		{"Memory request", c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, mib},
		{"Memory limit", c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, mib},
	} {
		reasons := byRow[row.name]
		first := ""
		if len(reasons) > 0 {
			first = reasons[0]
		}
		_, _ = fmt.Fprintf(tw, "    %s\t%s\t%s\n", row.name, change(row.cur, row.pro, row.format), first)
		for _, more := range reasons[min(1, len(reasons)):] {
			_, _ = fmt.Fprintf(tw, "    \t\t%s\n", more)
		}
	}
	_ = tw.Flush()
	for _, line := range strings.SplitAfter(rows.String(), "\n") {
		b.WriteString(strings.TrimRight(line, " \n"))
		if strings.HasSuffix(line, "\n") {
			b.WriteString("\n")
		}
	}
	for _, n := range notes {
		fmt.Fprintf(b, "    note: %s\n", n)
	}
}

func savingPhrase(v float64) string {
	switch {
	case math.Abs(v) < 0.005:
		return "no cost change"
	case v > 0:
		return fmt.Sprintf("saves ~$%.2f/month", v)
	default:
		return fmt.Sprintf("costs ~$%.2f/month more", -v)
	}
}
