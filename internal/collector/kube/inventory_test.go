package kube

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/trikorai/trikor/internal/domain"
)

func ptr[T any](v T) *T { return &v }

func meta(ns, name string, labels map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels}
}

func podSpec(cs ...corev1.Container) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: cs}}
}

func container(name, cpuReq, cpuLim, memReq, memLim string) corev1.Container {
	rl := func(cpu, mem string) corev1.ResourceList {
		l := corev1.ResourceList{}
		if cpu != "" {
			l[corev1.ResourceCPU] = resource.MustParse(cpu)
		}
		if mem != "" {
			l[corev1.ResourceMemory] = resource.MustParse(mem)
		}
		return l
	}
	return corev1.Container{
		Name:      name,
		Image:     name + ":1",
		Resources: corev1.ResourceRequirements{Requests: rl(cpuReq, memReq), Limits: rl(cpuLim, memLim)},
	}
}

func fixtures() []runtime.Object {
	jvm := container("api", "500m", "1", "1Gi", "1Gi")
	jvm.Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-XX:MaxRAMPercentage=75"}}
	return []runtime.Object{
		&appsv1.Deployment{ObjectMeta: meta("shop", "checkout", map[string]string{"team": "pay"}),
			Spec: appsv1.DeploymentSpec{Replicas: ptr[int32](3), Template: podSpec(jvm)}},
		&appsv1.Deployment{ObjectMeta: meta("shop", "frontend", nil),
			Spec: appsv1.DeploymentSpec{Template: podSpec(container("web", "100m", "", "128Mi", ""))}}, // replicas unset → 1
		&appsv1.StatefulSet{ObjectMeta: meta("db", "redis", nil),
			Spec: appsv1.StatefulSetSpec{Replicas: ptr[int32](1), Template: podSpec(container("redis", "", "", "", ""))}},
		&appsv1.DaemonSet{ObjectMeta: meta("kube-system", "node-agent", nil),
			Spec:   appsv1.DaemonSetSpec{Template: podSpec(container("agent", "50m", "", "64Mi", ""))},
			Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 4}},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("shop", "checkout-hpa", nil),
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "checkout"},
				MinReplicas:    ptr[int32](2), MaxReplicas: 10,
				Metrics: []autoscalingv2.MetricSpec{{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU,
						Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr[int32](70)}},
				}},
			}},
	}
}

func names(ws []domain.Workload) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.Ref.Namespace+"/"+string(w.Ref.Kind)+"/"+w.Ref.Name)
	}
	return out
}

func TestListWorkloadsFilters(t *testing.T) {
	tests := []struct {
		name   string
		filter Filter
		want   []string
	}{
		{"all, sorted", Filter{}, []string{"db/StatefulSet/redis", "kube-system/DaemonSet/node-agent", "shop/Deployment/checkout", "shop/Deployment/frontend"}},
		{"exclude", Filter{ExcludeNamespaces: []string{"kube-system"}}, []string{"db/StatefulSet/redis", "shop/Deployment/checkout", "shop/Deployment/frontend"}},
		{"include", Filter{Namespaces: []string{"shop"}}, []string{"shop/Deployment/checkout", "shop/Deployment/frontend"}},
		{"label selector", Filter{LabelSelector: "team=pay"}, []string{"shop/Deployment/checkout"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := NewInventory(fake.NewClientset(fixtures()...), dynClient(), "kind-gitsize")
			ws, err := inv.ListWorkloads(context.Background(), tt.filter)
			if err != nil {
				t.Fatal(err)
			}
			if got := names(ws); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListWorkloadsDetails(t *testing.T) {
	inv := NewInventory(fake.NewClientset(fixtures()...), dynClient(), "kind-gitsize")
	ws, err := inv.ListWorkloads(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]domain.Workload{}
	for _, w := range ws {
		byName[w.Ref.Name] = w
	}

	co := byName["checkout"]
	if co.Ref.Cluster != "kind-gitsize" || co.Replicas != 3 {
		t.Errorf("checkout ref/replicas = %+v / %d", co.Ref, co.Replicas)
	}
	wantRes := domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: 1 << 30, MemLimitBytes: 1 << 30}
	if c := co.Containers[0]; c.Current != wantRes || !c.IsJVM || c.Image != "api:1" {
		t.Errorf("checkout container = %+v", c)
	}
	if h := co.HPA; !h.Enabled || h.MinReplicas != 2 || h.MaxReplicas != 10 || h.CPUTargetPct == nil || *h.CPUTargetPct != 70 || h.MemTargetPct != nil {
		t.Errorf("checkout HPA = %+v", h)
	}

	if fe := byName["frontend"]; fe.Replicas != 1 || fe.HPA.Enabled || fe.Containers[0].IsJVM {
		t.Errorf("frontend = %+v", fe)
	}
	if r := byName["redis"].Containers[0].Current; r != (domain.Resources{}) {
		t.Errorf("redis resources should be unset, got %+v", r)
	}
	if na := byName["node-agent"]; na.Replicas != 4 {
		t.Errorf("daemonset replicas = %d, want 4", na.Replicas)
	}
}

func TestIsJVM(t *testing.T) {
	tests := []struct {
		name string
		c    corev1.Container
		want bool
	}{
		{"plain", corev1.Container{Command: []string{"nginx"}}, false},
		{"xmx in args", corev1.Container{Args: []string{"java", "-Xmx512m", "-jar", "app.jar"}}, true},
		{"java opts env", corev1.Container{Env: []corev1.EnvVar{{Name: "JAVA_OPTS", Value: ""}}}, true},
		{"marker in other env", corev1.Container{Env: []corev1.EnvVar{{Name: "OPTS", Value: "-Xms1g"}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isJVM(tt.c); got != tt.want {
				t.Errorf("isJVM = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckContext(t *testing.T) {
	tests := []struct {
		ctx     string
		wantErr bool
	}{
		{"kind-gitsize", false},
		{"", true},
		{"EKS-PROD", true},
		{"kind-gitsize-other", true},
	}
	for _, tt := range tests {
		t.Run(tt.ctx, func(t *testing.T) {
			if err := CheckContext(tt.ctx, DefaultAllowedContexts); (err != nil) != tt.wantErr {
				t.Errorf("CheckContext(%q) err = %v, wantErr %v", tt.ctx, err, tt.wantErr)
			}
		})
	}
}

func TestNewClientRefusesDisallowedContext(t *testing.T) {
	if _, err := NewClient("", "EKS-PROD", DefaultAllowedContexts); err == nil {
		t.Fatal("want error for disallowed context")
	}
	if _, err := NewDynamicClient("", "EKS-PROD", DefaultAllowedContexts); err == nil {
		t.Fatal("dynamic client: want error for disallowed context")
	}
}

// CreatedAt carries metadata.creationTimestamp for the age guard, for every workload kind.
func TestListWorkloadsCreatedAt(t *testing.T) {
	created := metav1.NewTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	m := meta("shop", "aged", nil)
	m.CreationTimestamp = created
	dep := &appsv1.Deployment{ObjectMeta: m, Spec: appsv1.DeploymentSpec{Template: podSpec(container("api", "100m", "", "64Mi", ""))}}
	sm := meta("shop", "db", nil)
	sm.CreationTimestamp = created
	sts := &appsv1.StatefulSet{ObjectMeta: sm, Spec: appsv1.StatefulSetSpec{Template: podSpec(container("db", "100m", "", "64Mi", ""))}}
	ws, err := NewInventory(fake.NewClientset(dep, sts), dynClient(), "kind-gitsize").ListWorkloads(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 {
		t.Fatalf("workloads = %d", len(ws))
	}
	for _, w := range ws {
		if !w.CreatedAt.Equal(created.Time) {
			t.Errorf("%s CreatedAt = %v, want %v", w.Ref.Name, w.CreatedAt, created.Time)
		}
	}
}

// An HPA whose utilization target is one container's CPU or memory (ContainerResource) depends
// on that container's request, and trikor does not model it per container: fail closed with a
// gap. An AverageValue target does not depend on requests and needs no gap.
func TestAttachHPAsContainerResource(t *testing.T) {
	hpa := func(name string, typ autoscalingv2.MetricTargetType, res corev1.ResourceName) autoscalingv2.HorizontalPodAutoscaler {
		target := autoscalingv2.MetricTarget{Type: typ}
		if typ == autoscalingv2.UtilizationMetricType {
			target.AverageUtilization = ptr[int32](60)
		} else {
			target.AverageValue = ptr(resource.MustParse("200m"))
		}
		return autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("shop", name+"-hpa", nil),
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: name},
				MaxReplicas:    5,
				Metrics: []autoscalingv2.MetricSpec{{
					Type:              autoscalingv2.ContainerResourceMetricSourceType,
					ContainerResource: &autoscalingv2.ContainerResourceMetricSource{Name: res, Container: "api", Target: target},
				}},
			}}
	}
	w := func(name string) domain.Workload {
		return domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: name}}
	}
	ws := []domain.Workload{w("cpu"), w("mem"), w("value")}
	attachHPAs(ws, []autoscalingv2.HorizontalPodAutoscaler{
		hpa("cpu", autoscalingv2.UtilizationMetricType, corev1.ResourceCPU),
		hpa("mem", autoscalingv2.UtilizationMetricType, corev1.ResourceMemory),
		hpa("value", autoscalingv2.AverageValueMetricType, corev1.ResourceCPU),
	})
	for i, want := range []string{
		`hpa cpu-hpa scales on container "api" cpu utilization (ContainerResource metric), which trikor does not model per container`,
		`hpa mem-hpa scales on container "api" memory utilization (ContainerResource metric), which trikor does not model per container`,
		"",
	} {
		got := strings.Join(ws[i].DetectionGaps, "; ")
		if got != want {
			t.Errorf("%s: gaps = %q, want %q", ws[i].Ref.Name, got, want)
		}
		if !ws[i].HPA.Enabled {
			t.Errorf("%s: HPA must still be recorded", ws[i].Ref.Name)
		}
	}
}
