package explain

import (
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

func TestRedactRestore(t *testing.T) {
	recs := []domain.Recommendation{
		{
			Workload: domain.WorkloadRef{
				Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "checkout",
			},
		},
		{
			Workload: domain.WorkloadRef{
				Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "cart",
			},
		},
		{
			Workload: domain.WorkloadRef{
				Cluster: "kind-gitsize", Namespace: "payments", Kind: domain.Deployment, Name: "checkout",
			},
		},
	}
	text := "shop/checkout and payments/checkout share namespace shop with cart"
	redacted, table := Redact(text, recs)
	for _, name := range []string{"shop", "checkout", "cart", "payments"} {
		if strings.Contains(redacted, name) {
			t.Fatalf("redacted still contains %q: %s", name, redacted)
		}
	}
	if !strings.Contains(redacted, "ns-") || !strings.Contains(redacted, "wl-") {
		t.Fatalf("expected placeholders, got %q", redacted)
	}
	got := Restore(redacted, table)
	if got != text {
		t.Fatalf("Restore = %q, want %q", got, text)
	}
}

func TestRedactEmpty(t *testing.T) {
	s, table := Redact("nothing to change", nil)
	if s != "nothing to change" || len(table) != 0 {
		t.Fatalf("got %q %v", s, table)
	}
}
