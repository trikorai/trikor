package kube

import (
	"context"
	"fmt"
	"math"

	"github.com/trikorai/trikor/internal/kubelist"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/trikorai/trikor/internal/domain"
)

// Autoscaler CRDs, read through the dynamic client (read-only).
var (
	VPAGVR          = schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}
	ScaledObjectGVR = schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}
)

// listCRD lists gvr in ns. A CRD that is not installed means "none" (nil, ""); no permission,
// or no dynamic client at all, means "unknown" and returns a gap for the recommender.
func (i *Inventory) listCRD(ctx context.Context, gvr schema.GroupVersionResource, ns string) ([]unstructured.Unstructured, string, error) {
	what := gvr.Resource + "." + gvr.Group
	if i.dyn == nil {
		return nil, what + " not checked (no dynamic client)", nil
	}
	items, err := kubelist.All(ctx, metav1.ListOptions{}, i.dyn.Resource(gvr).Namespace(ns).List,
		func(l *unstructured.UnstructuredList) []unstructured.Unstructured { return l.Items })
	switch {
	case apierrors.IsNotFound(err):
		return nil, "", nil
	case apierrors.IsForbidden(err):
		return nil, "no permission to list " + what, nil
	case err != nil:
		return nil, "", fmt.Errorf("list %s in %q: %w", what, ns, err)
	}
	return items, "", nil
}

// attachAutoscalers sets VPA and KEDA info (and detection gaps) on ws, all in namespace ns.
func (i *Inventory) attachAutoscalers(ctx context.Context, ns string, ws []domain.Workload) error {
	vpas, gap, err := i.listCRD(ctx, VPAGVR, ns)
	if err != nil {
		return err
	}
	addGap(ws, gap)
	for _, v := range vpas {
		kind, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "kind")
		name, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "name")
		mode, _, _ := unstructured.NestedString(v.Object, "spec", "updatePolicy", "updateMode")
		if mode == "" {
			mode = "Auto" // the VPA default
		}
		// Several VPAs on one workload: an active one always wins, so an Off VPA can never
		// hide a VPA that rewrites requests (the recommender skips any mode but Off).
		if w := find(ws, v.GetNamespace(), kind, name); w != nil && (w.VPA == nil || w.VPA.UpdateMode == "Off") {
			w.VPA = &domain.VPAInfo{Name: v.GetName(), UpdateMode: mode}
		}
	}

	sos, gap, err := i.listCRD(ctx, ScaledObjectGVR, ns)
	if err != nil {
		return err
	}
	addGap(ws, gap)
	for _, so := range sos {
		kind, _, _ := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "kind")
		name, _, _ := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "name")
		if kind == "" {
			kind = string(domain.Deployment) // the KEDA default
		}
		w := find(ws, so.GetNamespace(), kind, name)
		if w == nil {
			continue
		}
		k := &domain.KEDAInfo{Name: so.GetName(), MinReplicas: 0, MaxReplicas: 100} // KEDA defaults
		if v, ok, _ := unstructured.NestedInt64(so.Object, "spec", "minReplicaCount"); ok {
			k.MinReplicas = replicaCount(v)
		}
		if v, ok, _ := unstructured.NestedInt64(so.Object, "spec", "maxReplicaCount"); ok {
			k.MaxReplicas = replicaCount(v)
		}
		triggers, _, _ := unstructured.NestedSlice(so.Object, "spec", "triggers")
		for _, t := range triggers {
			if m, ok := t.(map[string]any); ok {
				if typ, _ := m["type"].(string); typ != "" {
					k.Triggers = append(k.Triggers, typ)
				}
			}
		}
		w.KEDA = k
	}
	return nil
}

// replicaCount converts a CR's int64 replica count, clamped to [0, MaxInt32] (never wrapped).
func replicaCount(v int64) int32 {
	return int32(min(max(v, 0), math.MaxInt32)) // #nosec G115 -- clamped to the int32 range
}

func addGap(ws []domain.Workload, gap string) {
	if gap == "" {
		return
	}
	for idx := range ws {
		ws[idx].DetectionGaps = append(ws[idx].DetectionGaps, gap)
	}
}

func find(ws []domain.Workload, ns, kind, name string) *domain.Workload {
	for idx := range ws {
		if r := ws[idx].Ref; r.Namespace == ns && string(r.Kind) == kind && r.Name == name {
			return &ws[idx]
		}
	}
	return nil
}
