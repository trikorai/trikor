package domain

import "testing"

func TestWorkloadRefString(t *testing.T) {
	tests := []struct {
		name string
		ref  WorkloadRef
		want string
	}{
		{"full", WorkloadRef{"kind-gitsize", "shop", Deployment, "checkout"}, "kind-gitsize/shop/Deployment/checkout"},
		{"empty cluster", WorkloadRef{Namespace: "db", Kind: StatefulSet, Name: "redis"}, "/db/StatefulSet/redis"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
