package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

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
	if api.InitCPUMilli != 1000 || api.InitMemBytes != 1<<30 {
		t.Errorf("largest init = %dm %d", api.InitCPUMilli, api.InitMemBytes)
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
