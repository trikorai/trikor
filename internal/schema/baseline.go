package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// BaselineV1 identifies the pre-change snapshot that `trikor pr` embeds in every PR body and
// `trikor verify` reads back, so verification needs no state outside the PR.
const BaselineV1 = "trikor.baseline/v1"

// Baseline is what a PR claimed: each container's values before the change, the values it
// expected, and the usage evidence they were computed from.
type Baseline struct {
	Schema     string             `json:"schema"`
	ID         string             `json:"id"`          // the PR's dedupe id
	RecordedAt string             `json:"recorded_at"` // RFC 3339, when the PR body was built
	Workloads  []BaselineWorkload `json:"workloads"`
}

// BaselineWorkload is one workload's claim.
type BaselineWorkload struct {
	Workload                   Workload            `json:"workload"`
	Confidence                 string              `json:"confidence"`
	EstimatedMonthlySavingUSD  float64             `json:"estimated_monthly_saving_usd"`
	CPURequestChangeMillicores int64               `json:"cpu_request_change_millicores"`
	MemoryRequestChangeBytes   int64               `json:"memory_request_change_bytes"`
	Containers                 []BaselineContainer `json:"containers"`
}

// BaselineContainer is one container's before/expected values and the usage before.
type BaselineContainer struct {
	Name     string    `json:"name"`
	Before   Resources `json:"before"`
	Expected Resources `json:"expected"`
	Usage    Usage     `json:"usage"`
}

// NewBaseline records recs (shown, not skipped) as the PR's claim.
func NewBaseline(id string, recs []domain.Recommendation, recordedAt time.Time) Baseline {
	b := Baseline{Schema: BaselineV1, ID: id, RecordedAt: recordedAt.UTC().Format(time.RFC3339), Workloads: []BaselineWorkload{}}
	for _, r := range recs {
		w := BaselineWorkload{
			Workload:   Workload{r.Workload.Cluster, r.Workload.Namespace, string(r.Workload.Kind), r.Workload.Name},
			Confidence: string(r.Confidence), EstimatedMonthlySavingUSD: r.MonthlySavings,
			CPURequestChangeMillicores: r.CPURequestChangeMilli, MemoryRequestChangeBytes: r.MemRequestChangeBytes,
			Containers: make([]BaselineContainer, 0, len(r.Containers)),
		}
		for _, c := range r.Containers {
			w.Containers = append(w.Containers, BaselineContainer{Name: c.Container, Before: resources(c.Current), Expected: resources(c.Proposed), Usage: usage(c.Usage)})
		}
		b.Workloads = append(b.Workloads, w)
	}
	return b
}

const (
	baselineOpen  = "<!-- " + BaselineV1 + "\n"
	baselineClose = "\n-->"
)

// BaselineMarker renders b as a hidden HTML comment for a PR body. The JSON is compact and
// HTML-escaped ("<", ">", "&" become < …), so it can never contain "-->" and end the comment early.
func BaselineMarker(b Baseline) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(b); err != nil {
		return "", fmt.Errorf("encode baseline: %w", err)
	}
	return baselineOpen + strings.TrimSpace(buf.String()) + baselineClose, nil
}

// ParseBaseline reads a baseline from a PR body (the marker) or from a bare JSON document.
// A body with several markers is refused: trikor never guesses which claim to verify.
func ParseBaseline(src []byte) (Baseline, error) {
	s := string(src)
	var raw string
	switch n := strings.Count(s, baselineOpen); {
	case n > 1:
		return Baseline{}, fmt.Errorf("found %d %s markers; pass one PR body", n, BaselineV1)
	case n == 1:
		rest := s[strings.Index(s, baselineOpen)+len(baselineOpen):]
		end := strings.Index(rest, baselineClose)
		if end < 0 {
			return Baseline{}, errors.New("baseline marker is not closed")
		}
		raw = rest[:end]
	case strings.HasPrefix(strings.TrimSpace(s), "{"):
		raw = s
	default:
		return Baseline{}, fmt.Errorf("no %s marker found (is this the body of a PR opened by trikor?)", BaselineV1)
	}
	var b Baseline // unknown fields are ignored: v1 only ever adds fields
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		return Baseline{}, fmt.Errorf("decode baseline: %w", err)
	}
	if b.Schema != BaselineV1 {
		return Baseline{}, fmt.Errorf("baseline schema %q, want %q", b.Schema, BaselineV1)
	}
	if len(b.Workloads) == 0 {
		return Baseline{}, errors.New("baseline lists no workloads")
	}
	return b, nil
}
