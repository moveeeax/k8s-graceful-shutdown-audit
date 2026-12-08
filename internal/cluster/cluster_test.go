package cluster

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/rules"
)

func TestListRendersWorkloadsThroughTheNormalParser(t *testing.T) {
	grace := int64(10)
	cs := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "api",
				Namespace: "prod",
				// Server-side noise that must not reach the rendered YAML.
				ResourceVersion: "99281",
				ManagedFields:   []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
				Annotations: map[string]string{
					"kubectl.kubernetes.io/last-applied-configuration": "{}",
				},
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
					Spec: corev1.PodSpec{
						TerminationGracePeriodSeconds: &grace,
						Containers: []corev1.Container{{
							Name:  "api",
							Image: "api:1",
							Lifecycle: &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{
								Sleep: &corev1.SleepAction{Seconds: 5},
							}},
						}},
					},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
			Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "api"}},
		},
		// A controller-owned pod duplicates its template and must be skipped.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:            "api-7c9d",
			Namespace:       "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "api-7c9d"}},
		}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      "debug",
			Namespace: "prod",
			Labels:    map[string]string{"app": "debug"},
		}},
	)

	srcs, err := NewWithClientset(cs).List(context.Background(), "prod")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var names []string
	for _, s := range srcs {
		names = append(names, s.Name)
		if strings.Contains(s.Data, "managedFields") || strings.Contains(s.Data, "resourceVersion") {
			t.Errorf("%s still carries server-side noise:\n%s", s.Name, s.Data)
		}
		if strings.Contains(s.Data, "last-applied-configuration") {
			t.Errorf("%s still carries the last-applied annotation", s.Name)
		}
	}
	joined := strings.Join(names, " ")
	for _, want := range []string{"cluster://prod/deployment/api", "cluster://prod/service/api", "cluster://prod/pod/debug"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing source %q in %v", want, names)
		}
	}
	if strings.Contains(joined, "api-7c9d") {
		t.Errorf("controller-owned pod should be skipped, got %v", names)
	}

	res, err := parse.Parse(srcs)
	if err != nil {
		t.Fatalf("parse rendered cluster YAML: %v", err)
	}
	var found bool
	for _, w := range res.Workloads {
		if w.Ref() != "Deployment prod/api" {
			continue
		}
		found = true
		if !w.ServiceBacked() {
			t.Error("the rendered Service should still link to the workload")
		}
		if w.Grace() != 10 {
			t.Errorf("grace = %d, want 10", w.Grace())
		}
	}
	if !found {
		t.Fatalf("Deployment prod/api not parsed back; got %d workloads", len(res.Workloads))
	}

	findings := rules.Evaluate(res.Workloads, rules.DefaultConfig())
	var graceFinding bool
	for _, f := range findings {
		if f.Rule == "GRACE_TOO_SHORT" && f.Workload == "Deployment prod/api" {
			graceFinding = true
			if f.Line == 0 {
				t.Error("a rendered cluster object should still get a line number")
			}
		}
	}
	if !graceFinding {
		t.Errorf("want GRACE_TOO_SHORT on the live deployment, got %v", findings)
	}
}

func TestListAllNamespaces(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "one"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "two"}},
	)
	srcs, err := NewWithClientset(cs).List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(srcs) != 2 {
		t.Fatalf("got %d sources, want 2", len(srcs))
	}
	if srcs[0].Name > srcs[1].Name {
		t.Errorf("sources should be sorted for stable output: %v", srcs)
	}
}

func TestClientSatisfiesLister(t *testing.T) {
	var _ Lister = NewWithClientset(fake.NewSimpleClientset())
}
