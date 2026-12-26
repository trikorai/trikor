package report

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"strings"

	_ "embed" // for go:embed
)

//go:embed report.html.tmpl
var htmlSource string

// htmlTmpl is parsed once; a parse error here is a programming error caught by the tests.
var htmlTmpl = template.Must(template.New("report").Funcs(template.FuncMap{
	"money":     money,
	"cpuChange": func(cur, prop int64) string { return change(cur, prop, cpu) },
	"memChange": func(cur, prop int64) string { return change(cur, prop, mem) },
	"ws":        func(r IdleRow) string { return r.Workload.Namespace + "/" + r.Workload.Name },
	"mul100":    func(f float64) float64 { return f * 100 },
}).Parse(htmlSource))

// HTML writes a self-contained HTML report (inline CSS, no JavaScript).
func HTML(w io.Writer, d Data) error {
	if err := htmlTmpl.Execute(w, Summarize(d)); err != nil {
		return fmt.Errorf("render html report: %w", err)
	}
	return nil
}

// JSON writes the summary (data plus totals) as indented JSON.
func JSON(w io.Writer, d Data) error {
	b, err := json.MarshalIndent(Summarize(d), "", "  ")
	if err != nil {
		return fmt.Errorf("encode json report: %w", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("write json report: %w", err)
	}
	return nil
}

// Markdown writes a GitHub-flavoured Markdown report.
func Markdown(w io.Writer, d Data) error {
	s := Summarize(d)
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	p("# trikor waste audit\n\n")
	p("Cluster: `%s` · Window: %s · Generated: %s\n\n", dash(s.Cluster), dash(s.Window), s.GeneratedAt.UTC().Format("2006-01-02 15:04 MST"))
	p("**%d workload(s), total saving ~%s/month**", len(s.Recommendations), money(s.TotalSaving))
	if len(s.Idle) > 0 {
		p(" · idle cost %s/month (CPU %s, mem %s)", money(s.TotalIdle), money(s.TotalIdleCPU), money(s.TotalIdleMem))
	}
	if len(s.GPU) > 0 {
		p(" · idle GPU %s/month", money(s.TotalGPU))
	}
	p("\n\n")

	if len(s.ByNamespace) > 0 {
		p("## By namespace\n\n| Namespace | Workloads | Saving $/mo | Idle $/mo | Idle CPU | Idle mem |\n|---|---|---|---|---|---|\n")
		for _, t := range s.ByNamespace {
			p("| %s | %d | %.2f | %.2f | %.2f | %.2f |\n", mdCell(t.Namespace), t.Workloads, t.Saving, t.IdleCost, t.IdleCPU, t.IdleMemory)
		}
		p("\n")
	}

	if len(s.ByGroup) > 0 {
		p("## By %s\n\n| %s | Workloads | Saving $/mo | Idle $/mo | Idle CPU | Idle mem |\n|---|---|---|---|---|---|\n", mdCell(s.GroupBy), mdCell(s.GroupBy))
		for _, t := range s.ByGroup {
			p("| %s | %d | %.2f | %.2f | %.2f | %.2f |\n", mdCell(t.Group), t.Workloads, t.Saving, t.IdleCost, t.IdleCPU, t.IdleMemory)
		}
		p("\n")
	}

	p("## Recommendations\n\n")
	if len(s.Recommendations) == 0 {
		p("_No recommendations._\n\n")
	} else {
		p("| Workload | Container | CPU req | CPU limit | Mem req | Mem limit | Confidence | Saving $/mo |\n|---|---|---|---|---|---|---|---|\n")
		for _, r := range s.Recommendations {
			for _, c := range r.Containers {
				p("| %s | %s | %s | %s | %s | %s | %s | %.2f |\n",
					mdCell(r.Workload.Namespace+"/"+r.Workload.Name), mdCell(c.Container),
					change(c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, cpu),
					change(c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, cpu),
					change(c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, mem),
					change(c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, mem),
					r.Confidence, r.MonthlySavings)
			}
		}
		for _, r := range s.Recommendations {
			p("\n### %s/%s (%s)\n\n", r.Workload.Namespace, r.Workload.Name, r.Workload.Kind)
			for _, c := range r.Containers {
				for _, reason := range c.Reasons {
					p("- `%s` %s\n", c.Container, reason)
				}
			}
		}
		p("\n")
	}

	if len(s.Idle) > 0 {
		p("## Idle cost\n\n| Workload | Container | Idle $/mo | CPU $/mo | Mem $/mo |\n|---|---|---|---|---|\n")
		for _, r := range s.Idle {
			p("| %s | %s | %.2f | %.2f | %.2f |\n", mdCell(r.Workload.Namespace+"/"+r.Workload.Name), mdCell(r.Container), r.MonthlyCost, r.CPUCost, r.MemCost)
		}
		p("\n")
	}

	if len(s.GPU) > 0 {
		p("## Idle / underused GPUs\n\n_Report-only (no PRs). Approximate T4-class $/GPU-hour._\n\n")
		p("| Workload | Container | GPUs | Util p95 %% | Idle hours %% | Idle $/mo |\n|---|---|---|---|---|---|\n")
		for _, r := range s.GPU {
			p("| %s | %s | %d | %.1f | %.0f | %.2f |\n",
				mdCell(r.Workload.Namespace+"/"+r.Workload.Name), mdCell(r.Container),
				r.Requested, r.UtilP95Pct, r.IdleHoursPct*100, r.MonthlyCost)
		}
		p("\n")
	}

	if len(s.Skipped) > 0 {
		p("## Skipped\n\n")
		for _, r := range s.Skipped {
			p("- %s/%s: %s\n", r.Workload.Namespace, r.Workload.Name, r.SkipReason)
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write markdown report: %w", err)
	}
	return nil
}

func money(v float64) string { return fmt.Sprintf("$%.2f", v) }

func cpu(m int64) string {
	if m == 0 {
		return "-"
	}
	return fmt.Sprintf("%dm", m)
}

func mem(b int64) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%dMi", b/(1<<20))
}

func change(cur, prop int64, format func(int64) string) string {
	if cur == prop {
		return format(cur)
	}
	return format(cur) + " → " + format(prop)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// mdCell escapes pipes so a name cannot break a table row.
func mdCell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }
