// Package explain optionally rewrites PR bodies with an LLM. It is off by default.
// Numbers always come from the recommender; this package may only rephrase them.
package explain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
)

const systemPrompt = `You rewrite Kubernetes rightsizing pull-request descriptions.
Rules:
- Rephrase and summarize only. Do not invent, estimate, or round any number.
- Every numeric value in your output must already appear in the JSON input or the deterministic body.
- Keep Markdown structure useful for a PR (short summary, risk note). Keep the HTML comment marker if present.
- Do not mention that you are an AI unless the deterministic body already does.`

// Writer turns recommendations + a deterministic body into an optional LLM rewrite.
type Writer struct {
	Enabled  bool
	Redact   bool
	Complete Completer
}

// PRBody returns an LLM rewrite of fallback, or fallback itself when disabled,
// when the API fails, or when the model invents a number not present in the input JSON.
func (w *Writer) PRBody(ctx context.Context, recs []domain.Recommendation, fallback string) (string, error) {
	if w == nil || !w.Enabled || w.Complete == nil {
		return fallback, nil
	}
	raw, err := json.Marshal(recs)
	if err != nil {
		return fallback, nil
	}
	inputJSON := string(raw)
	userBody := fallback
	jsonForCheck := inputJSON
	var table Redaction
	if w.Redact {
		userBody, table = Redact(fallback, recs)
		jsonForCheck, _ = Redact(inputJSON, recs)
	}
	user := fmt.Sprintf("Deterministic PR body:\n\n%s\n\nRecommendation JSON (source of truth for every number):\n%s\n\nRewrite the PR body. Do not introduce any number not present in the JSON.",
		userBody, jsonForCheck)
	out, err := w.Complete.Complete(ctx, systemPrompt, user)
	if err != nil {
		return fallback, nil
	}
	if w.Redact {
		out = Restore(out, table)
	}
	// Numbers must exist in the original (unredacted) JSON — restore first, then check.
	if !NumbersOK(inputJSON, out) {
		return fallback, nil
	}
	if strings.TrimSpace(out) == "" {
		return fallback, nil
	}
	return out, nil
}
