package kube

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/trikorai/trikor/internal/domain"
)

func schedNode(name string, labels map[string]string) *corev1.Node {
	n := node(name, labels, "4", "16Gi")
	n.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("3920m"), corev1.ResourceMemory: resource.MustParse("14Gi"),
		corev1.ResourcePods: resource.MustParse("110"),
	}
	return n
}

func req(cpu, mem string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem),
	}}
}

func schedPod(ns, name, nodeName string, owner *metav1.OwnerReference, labels map[string]string, spec corev1.PodSpec) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels}, Spec: spec}
	p.Spec.NodeName = nodeName
	p.Status.Phase = corev1.PodRunning
	if owner != nil {
		p.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return p
}

func TestSchedulingSnapshot(t *testing.T) {
	ctrl := true
	owner := func(kind, name string) *metav1.OwnerReference {
		return &metav1.OwnerReference{Kind: kind, Name: name, Controller: &ctrl}
	}
	app := corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: req("250m", "256Mi")}}}
	always := corev1.ContainerRestartPolicyAlways

	cordoned := schedNode("n2", map[string]string{"cloud.google.com/gke-nodepool": "pool-b"})
	cordoned.Spec.Unschedulable = true
	cordoned.Spec.Taints = []corev1.Taint{{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}}

	withInit := app
	withInit.InitContainers = []corev1.Container{
		{Name: "migrate", Resources: req("1", "1Gi")},
		{Name: "proxy", Resources: req("100m", "64Mi"), RestartPolicy: &always}, // native sidecar
	}
	withInit.NodeSelector = map[string]string{"disk": "ssd"}
	withInit.Tolerations = []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}

	withPVC := app
	withPVC.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-db-0"}}}}
	withSpread := app
	withSpread.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: "zone", WhenUnsatisfiable: corev1.DoNotSchedule}}
	softSpread := app
	softSpread.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: "zone", WhenUnsatisfiable: corev1.ScheduleAnyway}}
	antiAffinity := app
	antiAffinity.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: "kubernetes.io/hostname"}},
	}}

	mirror := schedPod("kube-system", "etcd-n1", "n1", owner("Node", "n1"), nil, app)
	mirror.Annotations = map[string]string{"kubernetes.io/config.mirror": "abc"}
	done := schedPod("shop", "job-1", "n1", owner("Job", "job"), nil, app)
	done.Status.Phase = corev1.PodSucceeded

	cs := fake.NewClientset(
		schedNode("n1", map[string]string{"node.kubernetes.io/instance-type": "e2-standard-4", "topology.kubernetes.io/zone": "us-central1-a"}),
		cordoned,
		// api-6d4f8 is api's ReplicaSet; api-v2's pods must not count as api's.
		schedPod("shop", "api-6d4f8-x", "n1", owner("ReplicaSet", "api-6d4f8"), map[string]string{"pod-template-hash": "6d4f8"}, withInit),
		schedPod("shop", "api-v2-7c9-y", "n1", owner("ReplicaSet", "api-v2-7c9"), map[string]string{"pod-template-hash": "7c9"}, app),
		schedPod("shop", "db-0", "n1", owner("StatefulSet", "db"), nil, withPVC),
		schedPod("shop", "spread", "n1", owner("ReplicaSet", "spread-1"), nil, withSpread),
		schedPod("shop", "soft", "n1", owner("ReplicaSet", "soft-1"), nil, softSpread),
		schedPod("shop", "anti", "n1", owner("ReplicaSet", "anti-1"), nil, antiAffinity),
		schedPod("kube-system", "proxy-n1", "n1", owner("DaemonSet", "proxy"), nil, app),
		schedPod("shop", "debug", "n1", nil, nil, app),
		mirror, done,
		schedPod("shop", "pending", "", owner("ReplicaSet", "api-6d4f8"), nil, app),
	)
	nodes, pods, err := NewInventory(cs, nil, "kind-gitsize").SchedulingSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("nodes = %+v", nodes)
	}
	n1, n2 := nodes[0], nodes[1]
	if n1.Name != "n1" || n1.AllocCPUMilli != 3920 || n1.AllocMemBytes != 14<<30 || n1.AllocPods != 110 || n1.Zone != "us-central1-a" || n1.InstanceType != "e2-standard-4" {
		t.Errorf("n1 = %+v", n1)
	}
	if !n2.Unschedulable || len(n2.Taints) != 1 || n2.Taints[0].Effect != "NoSchedule" || n2.Labels["cloud.google.com/gke-nodepool"] != "pool-b" {
		t.Errorf("n2 = %+v", n2)
	}

	by := map[string]SchedPod{}
	for _, p := range pods {
		by[p.Name] = p
	}
	if len(pods) != 9 {
		t.Errorf("want 9 scheduled, unfinished pods (no Succeeded, no unscheduled), got %d: %v", len(pods), by)
	}
	api := by["api-6d4f8-x"]
	if api.Workload != (domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}) || api.Controller != "ReplicaSet" {
		t.Errorf("api workload = %+v", api)
	}
	if len(api.Containers) != 2 || api.Containers[0].Name != "app" || api.Containers[0].CPUMilli != 250 || api.Containers[1].Name != "proxy" || api.Containers[1].CPUMilli != 100 {
		t.Errorf("app + native sidecar containers = %+v", api.Containers)
	}
	// migrate is declared before proxy, so it runs with no sidecar.
	if len(api.InitSteps) != 1 || api.InitSteps[0] != (InitStep{CPUMilli: 1000, MemBytes: 1 << 30, SidecarsBefore: 0}) || !api.Containers[1].Sidecar || api.Containers[0].Sidecar {
		t.Errorf("init steps = %+v, containers = %+v", api.InitSteps, api.Containers)
	}
	if api.NodeSelector["disk"] != "ssd" || len(api.Tolerations) != 1 || api.Tolerations[0].Operator != "Exists" {
		t.Errorf("selector/tolerations = %+v %+v", api.NodeSelector, api.Tolerations)
	}
	if by["api-v2-7c9-y"].Workload.Name != "api-v2" {
		t.Errorf("api-v2 pod resolved to %+v", by["api-v2-7c9-y"].Workload)
	}
	if db := by["db-0"]; db.Workload.Kind != domain.StatefulSet || !db.Zonal {
		t.Errorf("db-0 = %+v", db)
	}
	if !by["spread"].HardConstraints || by["soft"].HardConstraints || !by["anti"].HardConstraints {
		t.Errorf("hard constraints: spread %v soft %v anti %v", by["spread"].HardConstraints, by["soft"].HardConstraints, by["anti"].HardConstraints)
	}
	if p := by["proxy-n1"]; p.Controller != "DaemonSet" || p.Workload.Kind != domain.DaemonSet {
		t.Errorf("daemonset pod = %+v", p)
	}
	if p := by["debug"]; p.Controller != "" {
		t.Errorf("bare pod = %+v", p)
	}
	if p := by["etcd-n1"]; !p.Mirror {
		t.Errorf("mirror pod = %+v", p)
	}
}

// The autoscaler's eviction rules come from annotations and volumes, read as Cluster Autoscaler
// and Karpenter read them.
func TestSchedulingSnapshotEvictionRules(t *testing.T) {
	ctrl := true
	rs := &metav1.OwnerReference{Kind: "ReplicaSet", Name: "a-1", Controller: &ctrl}
	vol := func(name string, src corev1.VolumeSource) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: src}
	}
	empty := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	host := corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/log"}}
	cfg := corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}
	annotated := func(name string, ann map[string]string, vols ...corev1.Volume) *corev1.Pod {
		p := schedPod("shop", name, "n1", rs, map[string]string{"app": name}, corev1.PodSpec{Volumes: vols})
		p.Annotations = ann
		return p
	}
	disabled := schedNode("n2", nil)
	disabled.Annotations = map[string]string{"cluster-autoscaler.kubernetes.io/scale-down-disabled": "true"}
	pinnedK := schedNode("n3", nil)
	pinnedK.Annotations = map[string]string{"karpenter.sh/do-not-disrupt": "true"}

	cs := fake.NewClientset(schedNode("n1", nil), disabled, pinnedK,
		annotated("keep", map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict": "false"}),
		annotated("evict", map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict": "true"}),
		annotated("karp", map[string]string{"karpenter.sh/do-not-disrupt": "true"}),
		annotated("scratch", nil, vol("tmp", empty)),
		annotated("logs", nil, vol("logs", host)),
		annotated("config", nil, vol("cfg", cfg)),
		annotated("listed", map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes": "tmp, cache"}, vol("tmp", empty), vol("cache", empty)),
		annotated("partly", map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes": "tmp"}, vol("tmp", empty), vol("logs", host)),
	)
	nodes, pods, err := NewInventory(cs, nil, "kind-gitsize").SchedulingSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if nodes[0].ScaleDownDisabled || !nodes[1].ScaleDownDisabled || !nodes[2].ScaleDownDisabled {
		t.Errorf("scale-down disabled: n1 %v n2 %v n3 %v", nodes[0].ScaleDownDisabled, nodes[1].ScaleDownDisabled, nodes[2].ScaleDownDisabled)
	}
	by := map[string]SchedPod{}
	for _, p := range pods {
		by[p.Name] = p
	}
	if by["keep"].SafeToEvict != "false" || by["evict"].SafeToEvict != "true" || by["config"].SafeToEvict != "" || !by["karp"].DoNotDisrupt || by["keep"].DoNotDisrupt {
		t.Errorf("annotations: %+v", by)
	}
	for name, want := range map[string]bool{"scratch": true, "logs": true, "config": false, "listed": false, "partly": true} {
		if by[name].LocalStorage != want {
			t.Errorf("%s: LocalStorage = %v, want %v", name, by[name].LocalStorage, want)
		}
	}
	if by["keep"].Labels["app"] != "keep" {
		t.Errorf("labels (for PDB selectors) = %v", by["keep"].Labels)
	}
}

func TestDisruptionBudgets(t *testing.T) {
	pdb := func(ns, name string, sel *metav1.LabelSelector, allowed int32) *policyv1.PodDisruptionBudget {
		return &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       policyv1.PodDisruptionBudgetSpec{Selector: sel},
			Status:     policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: allowed},
		}
	}
	cs := fake.NewClientset(
		pdb("shop", "api", &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}, 1),
		pdb("shop", "all", &metav1.LabelSelector{}, 0), // empty selector: every pod in shop
		pdb("shop", "none", nil, 0),                    // nil selector: no pod
		pdb("other", "api", &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}, 3),
	)
	got, err := NewInventory(cs, nil, "kind-gitsize").DisruptionBudgets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[0].Key() != "other/api" || got[0].Allowed != 3 {
		t.Fatalf("budgets = %+v", got)
	}
	pods := []SchedPod{
		{Namespace: "shop", Name: "api-1", Labels: map[string]string{"app": "api"}},
		{Namespace: "shop", Name: "web-1", Labels: map[string]string{"app": "web"}},
		{Namespace: "kube-system", Name: "dns", Labels: map[string]string{"app": "api"}},
	}
	MatchBudgets(pods, got)
	want := map[string][]string{"api-1": {"shop/all", "shop/api"}, "web-1": {"shop/all"}, "dns": nil}
	for _, p := range pods {
		if !slices.Equal(p.PDBs, want[p.Name]) {
			t.Errorf("%s: PDBs = %v, want %v", p.Name, p.PDBs, want[p.Name])
		}
	}
}

func TestDisruptionBudgetsForbidden(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("list", "poddisruptionbudgets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, "", nil)
	})
	_, err := NewInventory(cs, nil, "kind-gitsize").DisruptionBudgets(context.Background())
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

// The scheduler's view of requests: sidecar order, pod-level resources, in-place resize.
func TestSchedulingSnapshotRequests(t *testing.T) {
	ctrl := true
	rs := &metav1.OwnerReference{Kind: "ReplicaSet", Name: "a-1", Controller: &ctrl}
	always := corev1.ContainerRestartPolicyAlways
	app := corev1.Container{Name: "app", Resources: req("500m", "1Gi")}

	ordered := schedPod("shop", "ordered", "n1", rs, nil, corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: "mesh", Resources: req("200m", "64Mi"), RestartPolicy: &always},
			{Name: "migrate", Resources: req("600m", "256Mi")},
			{Name: "log", Resources: req("50m", "32Mi"), RestartPolicy: &always},
			{Name: "warm", Resources: req("100m", "64Mi")},
		},
		Containers: []corev1.Container{app},
	})
	podLevel := schedPod("shop", "podlevel", "n1", rs, nil, corev1.PodSpec{
		Containers: []corev1.Container{app},
		Resources:  &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
	})
	status := func(cpu, mem string) corev1.ContainerStatus {
		r := req(cpu, mem)
		return corev1.ContainerStatus{Name: "app", Resources: &r}
	}
	// Spec resized down to 500m, still running at 900m: the scheduler counts the larger.
	resizing := schedPod("shop", "resizing", "n1", rs, nil, corev1.PodSpec{Containers: []corev1.Container{app}})
	resizing.Status.ContainerStatuses = []corev1.ContainerStatus{status("900m", "512Mi")}
	// An infeasible resize up to 500m: the scheduler counts what runs (300m).
	infeasible := schedPod("shop", "infeasible", "n1", rs, nil, corev1.PodSpec{Containers: []corev1.Container{app}})
	infeasible.Status.ContainerStatuses = []corev1.ContainerStatus{status("300m", "2Gi")}
	infeasible.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonInfeasible}}

	cs := fake.NewClientset(schedNode("n1", nil), ordered, podLevel, resizing, infeasible)
	_, pods, err := NewInventory(cs, nil, "kind-gitsize").SchedulingSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]SchedPod{}
	for _, p := range pods {
		by[p.Name] = p
	}
	o := by["ordered"]
	names := []string{}
	for _, c := range o.Containers {
		names = append(names, fmt.Sprintf("%s:%v", c.Name, c.Sidecar))
	}
	if !slices.Equal(names, []string{"app:false", "mesh:true", "log:true"}) {
		t.Errorf("containers = %v, want apps then sidecars in declaration order", names)
	}
	want := []InitStep{{CPUMilli: 600, MemBytes: 256 << 20, SidecarsBefore: 1}, {CPUMilli: 100, MemBytes: 64 << 20, SidecarsBefore: 2}}
	if !slices.Equal(o.InitSteps, want) {
		t.Errorf("init steps = %+v, want %+v", o.InitSteps, want)
	}
	if p := by["podlevel"]; p.PodCPUMilli != 2000 || p.PodMemBytes != 0 {
		t.Errorf("pod-level = %dm %d", p.PodCPUMilli, p.PodMemBytes)
	}
	if c := by["resizing"].Containers[0]; c.CPUMilli != 900 || c.MemBytes != 1<<30 {
		t.Errorf("resizing: %dm %d, want max(spec, running) = 900m 1Gi", c.CPUMilli, c.MemBytes)
	}
	if c := by["infeasible"].Containers[0]; c.CPUMilli != 300 || c.MemBytes != 2<<30 {
		t.Errorf("infeasible resize: %dm %d, want what runs = 300m 2Gi", c.CPUMilli, c.MemBytes)
	}
}

// Resources and constraints the node model does not simulate are listed per pod, so its node is
// never counted as freeable: extended resources (GPUs, anything vendor-prefixed), ephemeral
// storage, hugepages, host ports and DRA claims. Plain CPU/memory pods list nothing.
func TestSchedulingSnapshotUnmodeled(t *testing.T) {
	ctrl := true
	rs := &metav1.OwnerReference{Kind: "ReplicaSet", Name: "a-1", Controller: &ctrl}
	with := func(extra corev1.ResourceList, limitsOnly bool) corev1.ResourceRequirements {
		r := req("100m", "64Mi")
		if limitsOnly {
			r.Limits = extra
		} else {
			for k, v := range extra {
				r.Requests[k] = v
			}
		}
		return r
	}
	one := resource.MustParse("1")
	pod := func(name string, spec corev1.PodSpec) *corev1.Pod {
		return schedPod("shop", name, "n1", rs, nil, spec)
	}
	ctr := func(r corev1.ResourceRequirements) []corev1.Container {
		return []corev1.Container{{Name: "app", Resources: r}}
	}
	gpu := corev1.ResourceName("nvidia.com/gpu")
	cs := fake.NewClientset(schedNode("n1", nil),
		pod("plain", corev1.PodSpec{Containers: ctr(req("100m", "64Mi"))}),
		pod("gpu", corev1.PodSpec{Containers: ctr(with(corev1.ResourceList{gpu: one}, false))}),
		pod("gpu-limit", corev1.PodSpec{Containers: ctr(with(corev1.ResourceList{gpu: one}, true))}), // requests default to limits
		pod("scratch", corev1.PodSpec{Containers: ctr(with(corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}, false))}),
		pod("huge", corev1.PodSpec{Containers: ctr(with(corev1.ResourceList{"hugepages-2Mi": resource.MustParse("128Mi")}, false))}),
		pod("dongle", corev1.PodSpec{Containers: ctr(with(corev1.ResourceList{"example.com/dongle": one}, false))}),
		pod("init-gpu", corev1.PodSpec{Containers: ctr(req("100m", "64Mi")),
			InitContainers: []corev1.Container{{Name: "warm", Resources: with(corev1.ResourceList{gpu: one}, false)}}}),
		pod("pod-level", corev1.PodSpec{Containers: ctr(req("100m", "64Mi")),
			Resources: &corev1.ResourceRequirements{Requests: corev1.ResourceList{"hugepages-1Gi": resource.MustParse("1Gi")}}}),
		pod("port", corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: req("100m", "64Mi"),
			Ports: []corev1.ContainerPort{{ContainerPort: 80}, {ContainerPort: 9100, HostPort: 9100}}}}}),
		pod("no-host-port", corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: req("100m", "64Mi"),
			Ports: []corev1.ContainerPort{{ContainerPort: 80}}}}}),
		pod("dra", corev1.PodSpec{Containers: ctr(req("100m", "64Mi")),
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu"}}}),
		pod("both", corev1.PodSpec{Containers: []corev1.Container{{Name: "app",
			Resources: with(corev1.ResourceList{gpu: one, corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}, false),
			Ports:     []corev1.ContainerPort{{ContainerPort: 80, HostPort: 80}}}}}),
	)
	_, pods, err := NewInventory(cs, nil, "kind-gitsize").SchedulingSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"plain":        nil,
		"gpu":          {"nvidia.com/gpu"},
		"gpu-limit":    {"nvidia.com/gpu"},
		"scratch":      {"ephemeral-storage"},
		"huge":         {"hugepages-2Mi"},
		"dongle":       {"example.com/dongle"},
		"init-gpu":     {"nvidia.com/gpu"},
		"pod-level":    {"hugepages-1Gi"},
		"port":         {"host port"},
		"no-host-port": nil,
		"dra":          {"resource claim (DRA)"},
		"both":         {"ephemeral-storage", "host port", "nvidia.com/gpu"},
	}
	for _, p := range pods {
		if !slices.Equal(p.Unmodeled, want[p.Name]) {
			t.Errorf("%s: Unmodeled = %q, want %q", p.Name, p.Unmodeled, want[p.Name])
		}
	}
	if len(pods) != len(want) {
		t.Errorf("%d pods, want %d", len(pods), len(want))
	}
}

// A pod's PersistentVolumeClaims (and generic ephemeral volumes, whose claim is <pod>-<volume>)
// are resolved to their PersistentVolume: one pinned to a node (local, hostPath, or node affinity
// on anything but a zone or region) cannot move, so it is unmodeled; a zonal one only moves
// within its zone, as before. A claim that is unbound or not found fails closed too.
func TestVolumePlacement(t *testing.T) {
	ctrl := true
	rs := &metav1.OwnerReference{Kind: "ReplicaSet", Name: "a-1", Controller: &ctrl}
	claimVol := func(claim string) corev1.Volume {
		return corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}
	}
	pod := func(name string, vols ...corev1.Volume) *corev1.Pod {
		return schedPod("shop", name, "n1", rs, nil, corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: req("100m", "64Mi")}}, Volumes: vols})
	}
	affinity := func(key string) *corev1.VolumeNodeAffinity {
		return &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{"x"}}}}}}}
	}
	pv := func(name string, src corev1.PersistentVolumeSource, aff *corev1.VolumeNodeAffinity) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: src, NodeAffinity: aff}}
	}
	pvc := func(name, volume string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: volume}}
	}
	csi := corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "ebs.csi.aws.com", VolumeHandle: "vol-1"}}
	eph := corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}}
	cs := fake.NewClientset(schedNode("n1", nil),
		pod("ebs", claimVol("ebs")), pod("ebs-csi-zone", claimVol("ebs-csi-zone")),
		pod("local", claimVol("local")), pod("hostpath", claimVol("hostpath")), pod("by-host", claimVol("by-host")),
		pod("unbound", claimVol("unbound")), pod("missing", claimVol("missing")), pod("eph", eph), pod("none"),
		pv("pv-ebs", csi, affinity("topology.kubernetes.io/zone")),
		pv("pv-ebs-csi", csi, affinity("topology.ebs.csi.aws.com/zone")),
		pv("pv-local", corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt"}}, affinity("kubernetes.io/hostname")),
		pv("pv-hostpath", corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/data"}}, nil),
		pv("pv-by-host", csi, affinity("kubernetes.io/hostname")),
		pv("pv-eph", csi, affinity("topology.kubernetes.io/region")),
		pvc("ebs", "pv-ebs"), pvc("ebs-csi-zone", "pv-ebs-csi"), pvc("local", "pv-local"), pvc("hostpath", "pv-hostpath"),
		pvc("by-host", "pv-by-host"), pvc("unbound", ""), pvc("eph-scratch", "pv-eph"),
	)
	inv := NewInventory(cs, nil, "kind-gitsize")
	_, pods, err := inv.SchedulingSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	placement, err := inv.VolumePlacement(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	MarkVolumes(pods, placement, true)
	pinned := []string{"node-pinned volume"}
	unbound := []string{"volume placement unknown (claim not bound or not found)"}
	want := map[string]struct {
		unmodeled []string
		zonal     bool
	}{
		"ebs": {nil, true}, "ebs-csi-zone": {nil, true}, "eph": {nil, true}, "none": {nil, false},
		"local": {pinned, true}, "hostpath": {pinned, true}, "by-host": {pinned, true},
		"unbound": {unbound, true}, "missing": {unbound, true},
	}
	for _, p := range pods {
		w := want[p.Name]
		if !slices.Equal(p.Unmodeled, w.unmodeled) || p.Zonal != w.zonal {
			t.Errorf("%s: Unmodeled %q, Zonal %v; want %q, %v", p.Name, p.Unmodeled, p.Zonal, w.unmodeled, w.zonal)
		}
	}
	// Without permission to read volumes, every pod with a claim fails closed.
	unknown := slices.Clone(pods)
	for i := range unknown {
		unknown[i].Unmodeled = nil
	}
	MarkVolumes(unknown, nil, false)
	for _, p := range unknown {
		has := p.Name != "none"
		if got := slices.Equal(p.Unmodeled, []string{"volume placement unknown (no permission to read PersistentVolumes)"}); got != has {
			t.Errorf("%s (volumes unreadable): Unmodeled %q", p.Name, p.Unmodeled)
		}
	}
}

func TestVolumePlacementForbidden(t *testing.T) {
	for _, res := range []string{"persistentvolumes", "persistentvolumeclaims"} {
		cs := fake.NewClientset()
		cs.PrependReactor("list", res, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: res}, "", nil)
		})
		if _, err := NewInventory(cs, nil, "kind-gitsize").VolumePlacement(context.Background()); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s forbidden: err = %v, want ErrForbidden", res, err)
		}
	}
}
