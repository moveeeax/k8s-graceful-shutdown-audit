// Package cluster is the only part of the tool that talks to an API server.
//
// It renders live workloads back into YAML and hands them to the normal parser,
// so --cluster and a directory of manifests go through exactly the same rules.
// Everything sits behind the Lister interface, which is how the tests cover
// this path without a cluster.
package cluster

import (
	"context"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
)

// Lister produces manifest sources from somewhere live.
type Lister interface {
	List(ctx context.Context, namespace string) ([]parse.Source, error)
}

// Client lists workloads through client-go.
type Client struct {
	clientset kubernetes.Interface
	// Context is only kept for error messages.
	Context string
}

// New builds a Client from the usual kubeconfig resolution rules (KUBECONFIG,
// ~/.kube/config, in-cluster service account).
func New(kubeconfig, kubecontext string) (*Client, error) {
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		loading.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubecontext != "" {
		overrides.CurrentContext = kubecontext
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}
	return &Client{clientset: cs, Context: kubecontext}, nil
}

// NewWithClientset wraps an existing clientset, including a fake one.
func NewWithClientset(cs kubernetes.Interface) *Client { return &Client{clientset: cs} }

// List fetches every pod-carrying object plus the Services and
// PodDisruptionBudgets the rules need to decide what is taking traffic.
// An empty namespace means all namespaces.
func (c *Client) List(ctx context.Context, namespace string) ([]parse.Source, error) {
	var out []parse.Source
	add := func(kind, ns, name string, obj any) error {
		b, err := sigsyaml.Marshal(obj)
		if err != nil {
			return err
		}
		out = append(out, parse.Source{
			Name: fmt.Sprintf("cluster://%s/%s/%s", ns, strings.ToLower(kind), name),
			Data: string(b),
		})
		return nil
	}
	opts := metav1.ListOptions{}

	deploys, err := c.clientset.AppsV1().Deployments(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	for i := range deploys.Items {
		o := deploys.Items[i]
		clean(&o.ObjectMeta)
		o.Status = appsv1.DeploymentStatus{}
		o.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
		if err := add("Deployment", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	sts, err := c.clientset.AppsV1().StatefulSets(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	for i := range sts.Items {
		o := sts.Items[i]
		clean(&o.ObjectMeta)
		o.Status = appsv1.StatefulSetStatus{}
		o.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSet"}
		if err := add("StatefulSet", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	ds, err := c.clientset.AppsV1().DaemonSets(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list daemonsets: %w", err)
	}
	for i := range ds.Items {
		o := ds.Items[i]
		clean(&o.ObjectMeta)
		o.Status = appsv1.DaemonSetStatus{}
		o.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"}
		if err := add("DaemonSet", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	cj, err := c.clientset.BatchV1().CronJobs(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list cronjobs: %w", err)
	}
	for i := range cj.Items {
		o := cj.Items[i]
		clean(&o.ObjectMeta)
		o.TypeMeta = metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"}
		if err := add("CronJob", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	svcs, err := c.clientset.CoreV1().Services(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	for i := range svcs.Items {
		o := svcs.Items[i]
		clean(&o.ObjectMeta)
		o.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}
		if err := add("Service", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	pdbs, err := c.clientset.PolicyV1().PodDisruptionBudgets(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", err)
	}
	for i := range pdbs.Items {
		o := pdbs.Items[i]
		clean(&o.ObjectMeta)
		o.TypeMeta = metav1.TypeMeta{APIVersion: "policy/v1", Kind: "PodDisruptionBudget"}
		if err := add("PodDisruptionBudget", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	// Controller-owned pods are skipped: their template is already audited
	// through the controller, and reporting both doubles every finding.
	pods, err := c.clientset.CoreV1().Pods(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	for i := range pods.Items {
		o := pods.Items[i]
		if len(o.OwnerReferences) > 0 {
			continue
		}
		clean(&o.ObjectMeta)
		o.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
		if err := add("Pod", o.Namespace, o.Name, o); err != nil {
			return nil, err
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// clean drops the server-side noise that would otherwise dominate the rendered
// YAML and push every line number around.
func clean(m *metav1.ObjectMeta) {
	m.ManagedFields = nil
	m.ResourceVersion = ""
	m.UID = ""
	m.Generation = 0
	m.SelfLink = ""
	delete(m.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
	if len(m.Annotations) == 0 {
		m.Annotations = nil
	}
}
