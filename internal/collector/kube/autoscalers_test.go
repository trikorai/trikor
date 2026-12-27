package kube

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/trikorai/trikor/internal/domain"
)

// dynClient serves VPAs and ScaledObjects (the fake panics on unregistered list kinds).
func dynClient(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		VPAGVR: "VerticalPodAutoscalerList", ScaledObjectGVR: "ScaledObjectList",
	}, objs...)
}

func vpa(ns, name, kind, target, mode string) *unstructured.Unstructured {
	spec := map[string]any{"targetRef": map[string]any{"apiVersion": "apps/v1", "kind": kind, "name": target}}
	if mode != "" {
		spec["updatePolicy"] = map[string]any{"updateMode": mode}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling.k8s.io/v1", "kind": "VerticalPodAutoscaler",
		"metadata": map[string]any{"namespace": ns, "name": name}, "spec": spec,
	}}
}

func scaledObject(ns, name, target string, spec map[string]any) *unstructured.Unstructured {
	spec["scaleTargetRef"] = map[string]any{"name": target}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
		"metadata": map[string]any{"namespace": ns, "name": name}, "spec": spec,
	}}
}

func batchFixtures() []runtime.Object {
	gpu := container("trainer", "1", "", "4Gi", "")
	gpu.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}
	return []runtime.Object{
		&appsv1.Deployment{ObjectMeta: meta("shop", "worker", nil),
			Spec: appsv1.DeploymentSpec{Replicas: ptr[int32](2), Template: podSpec(container("w", "200m", "", "256Mi", ""))}},
		&appsv1.Deployment{ObjectMeta: meta("ml", "train", nil),
			Spec: appsv1.DeploymentSpec{Template: podSpec(gpu)}},
		&batchv1.CronJob{ObjectMeta: meta("shop", "backup", nil), Spec: batchv1.CronJobSpec{
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: podSpec(container("dump", "500m", "", "1Gi", ""))}}}},
		&batchv1.Job{ObjectMeta: meta("shop", "migrate", nil), Spec: batchv1.JobSpec{Parallelism: ptr[int32](3),
			Template: podSpec(container("m", "100m", "", "128Mi", ""))}},
		// A run of the CronJob: covered by the CronJob, not listed on its own.
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "backup-29000000",
			OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: "backup", APIVersion: "batch/v1"}}},
			Spec: batchv1.JobSpec{Template: podSpec(container("dump", "500m", "", "1Gi", ""))}},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("shop", "keda-hpa-worker", nil),
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "worker"},
				MaxReplicas:    20,
				Metrics: []autoscalingv2.MetricSpec{{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceMemory,
						Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr[int32](80)}},
				}},
			}},
	}
}

func TestListWorkloadsBatchGPUAndAutoscalers(t *testing.T) {
	dyn := dynClient(
		vpa("shop", "frontend-vpa", "Deployment", "frontend", "Off"),
		vpa("db", "redis-vpa", "StatefulSet", "redis", ""), // unset = Auto
		vpa("shop", "wrong-kind", "StatefulSet", "worker", "Auto"),
		scaledObject("shop", "worker", "worker", map[string]any{
			"minReplicaCount": int64(1), "maxReplicaCount": int64(20),
			"triggers": []any{map[string]any{"type": "prometheus"}, map[string]any{"type": "memory"}},
		}),
	)
	inv := NewInventory(fake.NewClientset(append(fixtures(), batchFixtures()...)...), dyn, "kind-gitsize")
	ws, err := inv.ListWorkloads(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]domain.Workload{}
	for _, w := range ws {
		by[string(w.Ref.Kind)+"/"+w.Ref.Name] = w
		if len(w.DetectionGaps) > 0 {
			t.Errorf("%s: unexpected gaps %v", w.Ref, w.DetectionGaps)
		}
	}
	if _, ok := by["Job/backup-29000000"]; ok {
		t.Error("a Job owned by a CronJob must not be listed separately")
	}
	if cj := by["CronJob/backup"]; cj.Replicas != 1 || cj.Containers[0].Current.CPURequestMilli != 500 {
		t.Errorf("cronjob = %+v", cj)
	}
	if j := by["Job/migrate"]; j.Replicas != 3 {
		t.Errorf("job parallelism = %d, want 3", j.Replicas)
	}
	if g := by["Deployment/train"].Containers[0].GPUs; g != 2 {
		t.Errorf("gpus = %d, want 2", g)
	}
	if v := by["Deployment/frontend"].VPA; v == nil || v.Name != "frontend-vpa" || v.UpdateMode != "Off" {
		t.Errorf("frontend VPA = %+v", v)
	}
	if v := by["StatefulSet/redis"].VPA; v == nil || v.UpdateMode != "Auto" {
		t.Errorf("redis VPA = %+v (unset mode must read as Auto)", v)
	}
	w := by["Deployment/worker"]
	if w.VPA != nil {
		t.Errorf("a VPA for a StatefulSet named worker must not attach to the Deployment: %+v", w.VPA)
	}
	if k := w.KEDA; k == nil || k.Name != "worker" || !reflect.DeepEqual(k.Triggers, []string{"prometheus", "memory"}) || k.MinReplicas != 1 || k.MaxReplicas != 20 {
		t.Errorf("worker KEDA = %+v", k)
	}
	if h := w.HPA; !h.Enabled || h.MemTargetPct == nil || *h.MemTargetPct != 80 {
		t.Errorf("worker HPA (memory target) = %+v", h)
	}
}

// KEDA defaults: kind Deployment, minReplicaCount 0, maxReplicaCount 100.
func TestKEDADefaults(t *testing.T) {
	dyn := dynClient(scaledObject("shop", "fe", "frontend", map[string]any{"triggers": []any{map[string]any{"type": "cpu"}}}))
	ws, err := NewInventory(fake.NewClientset(fixtures()...), dyn, "c").ListWorkloads(context.Background(), Filter{Namespaces: []string{"shop"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.Ref.Name == "frontend" {
			if k := w.KEDA; k == nil || k.MinReplicas != 0 || k.MaxReplicas != 100 {
				t.Errorf("KEDA = %+v", k)
			}
			return
		}
	}
	t.Fatal("frontend not listed")
}

// Unknown is not absent: forbidden lookups (or no dynamic client) become DetectionGaps; a CRD
// that is not installed means there are none.
func TestAutoscalerDetectionGaps(t *testing.T) {
	forbidden := func(res string) *dynfake.FakeDynamicClient {
		d := dynClient()
		d.PrependReactor("list", res, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: res}, "", nil)
		})
		return d
	}
	notInstalled := dynClient()
	notInstalled.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "")
	})
	tests := []struct {
		name string
		inv  *Inventory
		want string // "" = no gaps
	}{
		{"CRDs not installed", NewInventory(fake.NewClientset(fixtures()...), notInstalled, "c"), ""},
		{"VPA forbidden", NewInventory(fake.NewClientset(fixtures()...), forbidden("verticalpodautoscalers"), "c"), "no permission to list verticalpodautoscalers.autoscaling.k8s.io"},
		{"KEDA forbidden", NewInventory(fake.NewClientset(fixtures()...), forbidden("scaledobjects"), "c"), "no permission to list scaledobjects.keda.sh"},
		{"no dynamic client", NewInventory(fake.NewClientset(fixtures()...), nil, "c"), "not checked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, err := tt.inv.ListWorkloads(context.Background(), Filter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range ws {
				got := strings.Join(w.DetectionGaps, "; ")
				if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
					t.Errorf("%s: gaps = %q, want %q", w.Ref.Name, got, tt.want)
				}
			}
		})
	}
}

// Two VPAs on one workload: an Off one must never hide an active one, whatever the list order.
func TestActiveVPAWins(t *testing.T) {
	for _, names := range [][2]string{{"a-off", "b-auto"}, {"b-off", "a-auto"}} {
		dyn := dynClient(vpa("shop", names[0], "Deployment", "frontend", "Off"), vpa("shop", names[1], "Deployment", "frontend", ""))
		ws, err := NewInventory(fake.NewClientset(fixtures()...), dyn, "c").ListWorkloads(context.Background(), Filter{Namespaces: []string{"shop"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.Ref.Name == "frontend" && (w.VPA == nil || w.VPA.UpdateMode != "Auto" || w.VPA.Name != names[1]) {
				t.Errorf("order %v: VPA = %+v, want the active one", names, w.VPA)
			}
		}
	}
}

// KEDA replica counts come from a CR as int64: out-of-range values are clamped, never wrapped
// into a negative or tiny int32.
func TestReplicaCount(t *testing.T) {
	for _, tt := range []struct {
		in   int64
		want int32
	}{{0, 0}, {5, 5}, {-3, 0}, {math.MaxInt32, math.MaxInt32}, {math.MaxInt32 + 1, math.MaxInt32}, {1 << 40, math.MaxInt32}} {
		if got := replicaCount(tt.in); got != tt.want {
			t.Errorf("replicaCount(%d) = %d, want %d", tt.in, got, tt.want)
		}
	}
}
