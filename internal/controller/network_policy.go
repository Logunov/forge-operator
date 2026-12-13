/*
Copyright 2026 Dan Molik.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// roleLabel marks pods by what they are, where the shared app.kubernetes.io
// labels don't tell Gitea and runner pods apart.
const (
	roleLabel  = "hyperspike.io/role"
	roleRunner = "runner"
)

// Labels naming the Forge a pod belongs to or works for, such as the Forge
// a runner pod registers with. A Forge's name alone isn't unique across
// namespaces, so its namespace is a label of its own.
const (
	instanceLabel          = "hyperspike.io/instance"
	instanceNamespaceLabel = "hyperspike.io/instance-namespace"
)

// forgeLabels label a pod as working for forge; none for a zero key.
func forgeLabels(forge types.NamespacedName) map[string]string {
	if forge.Name == "" {
		return nil
	}
	return map[string]string{instanceLabel: forge.Name, instanceNamespaceLabel: forge.Namespace}
}

// Defaults for NetworkPolicySpec peers.
const (
	nginxNamespace           = "ingress-nginx"
	openShiftIngressLabel    = "network.openshift.io/policy-group"
	zalandoOperatorNamespace = "postgres-operator"
	cnpgOperatorNamespace    = "cnpg-system"
	valkeyOperatorNamespace  = "valkey-operator-system"
	namespaceNameLabel       = "kubernetes.io/metadata.name"
)

// Metrics ports of the database and cache exporters.
const (
	postgresMetricsPort = 9187
	valkeyMetricsPort   = 9121
)

func namespacePeer(name string) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{namespaceNameLabel: name},
	}}
}

// giteaPodSelector selects the Gitea pods of an instance. Runner pods share
// the app.kubernetes.io labels, so they are excluded by role.
func giteaPodSelector(gitea *hyperv1.Forge) metav1.LabelSelector {
	return metav1.LabelSelector{
		MatchLabels: labels(gitea.Name),
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: roleLabel, Operator: metav1.LabelSelectorOpNotIn, Values: []string{roleRunner},
		}},
	}
}

// ingressPeers returns spec.networkPolicy.ingressFrom, or the default for the
// Ingress class; ok is false when the class has no default. Gateway
// implementations run their proxies in no standard place, so spec.gateway
// has no default.
func ingressPeers(gitea *hyperv1.Forge) (peers []netv1.NetworkPolicyPeer, ok bool) {
	if np := gitea.Spec.NetworkPolicy; len(np.IngressFrom) > 0 {
		return np.IngressFrom, true
	}
	if gitea.Spec.Gateway != nil {
		return nil, false
	}
	switch gitea.Spec.Ingress.ClassName {
	case "", defaultIngressClass:
		return []netv1.NetworkPolicyPeer{namespacePeer(nginxNamespace)}, true
	case openShiftIngressClass:
		return []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{openShiftIngressLabel: "ingress"},
		}}}, true
	}
	return nil, false
}

func metricsPeers(gitea *hyperv1.Forge) []netv1.NetworkPolicyPeer {
	if np := gitea.Spec.NetworkPolicy; len(np.MetricsFrom) > 0 {
		return np.MetricsFrom
	}
	return []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}}
}

func operatorPeers(gitea *hyperv1.Forge, defaultNamespace string) []netv1.NetworkPolicyPeer {
	if np := gitea.Spec.NetworkPolicy; len(np.OperatorsFrom) > 0 {
		return np.OperatorsFrom
	}
	return []netv1.NetworkPolicyPeer{namespacePeer(defaultNamespace)}
}

func namedPort(name string) []netv1.NetworkPolicyPort {
	tcp := corev1.ProtocolTCP
	p := intstr.FromString(name)
	return []netv1.NetworkPolicyPort{{Protocol: &tcp, Port: &p}}
}

func numberedPort(n int) []netv1.NetworkPolicyPort {
	tcp := corev1.ProtocolTCP
	p := intstr.FromInt(n)
	return []netv1.NetworkPolicyPort{{Protocol: &tcp, Port: &p}}
}

// forgeClients are the sorted namespaces of the operator's objects that
// work for a Forge, whose pods its NetworkPolicies admit.
type forgeClients struct {
	// runners hold Runners that register with it.
	runners []string
	// woodpeckers hold Woodpeckers that build it.
	woodpeckers []string
}

// forgeClientPeer admits the pods with role that work for gitea: pods
// labeled with that role and this Forge, in namespaces, which hold the
// objects that run them. Labels alone aren't enough, since anyone who can
// create a pod can set them; the namespaces bound who that is. None with
// no namespaces. With clientScope Cluster it admits any pod with role, in
// any namespace.
func forgeClientPeer(gitea *hyperv1.Forge, role string, namespaces []string) []netv1.NetworkPolicyPeer {
	if clusterClientScope(gitea) {
		return []netv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{roleLabel: role}},
		}}
	}
	if len(namespaces) == 0 {
		return nil
	}
	pods := forgeLabels(client.ObjectKeyFromObject(gitea))
	pods[roleLabel] = role
	return []netv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: namespaceNameLabel, Operator: metav1.LabelSelectorOpIn, Values: namespaces,
		}}},
		PodSelector: &metav1.LabelSelector{MatchLabels: pods},
	}}
}

// clusterClientScope is whether gitea admits any runner and Woodpecker pod
// rather than only its own: spec.networkPolicy.clientScope, or when that is
// unset, the scope status.clientScope recorded.
func clusterClientScope(gitea *hyperv1.Forge) bool {
	if np := gitea.Spec.NetworkPolicy; np != nil && np.ClientScope != "" {
		return np.ClientScope == hyperv1.ClientScopeCluster
	}
	return gitea.Status.ClientScope == hyperv1.ClientScopeCluster
}

// resolveClientScope records in status the scope an unset
// spec.networkPolicy.clientScope stands for, once. A Forge whose status is
// still empty is new, and gets Forge. One with a status was reconciled by an
// earlier release, which admitted every runner in the cluster; its runners
// with spec.remote or a connection, and its pods not yet relabeled, rely on
// that, so it keeps Cluster, with a Warning event saying how to narrow it.
func (r *ForgeReconciler) resolveClientScope(gitea *hyperv1.Forge) {
	if gitea.Status.ClientScope != "" {
		return
	}
	if forgeIsNew(gitea) {
		gitea.Status.ClientScope = hyperv1.ClientScopeForge
		return
	}
	gitea.Status.ClientScope = hyperv1.ClientScopeCluster
	if np := gitea.Spec.NetworkPolicy; np != nil && np.Enabled && np.ClientScope == "" {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, "NetworkPolicyClientScope", "Reconcile",
			"this Forge predates spec.networkPolicy.clientScope, so its NetworkPolicies still admit every runner "+
				"and Woodpecker pod in the cluster; set clientScope: Forge to admit only its own")
	}
}

// forgeIsNew is whether no reconcile has written gitea's status yet.
func forgeIsNew(gitea *hyperv1.Forge) bool {
	st := gitea.Status
	return len(st.Conditions) == 0 && !st.Ready && st.Backup == nil &&
		st.Image == "" && st.Version == "" && st.Host == ""
}

// giteaNetworkPolicy admits the clients of Gitea's HTTP and SSH ports.
func giteaNetworkPolicy(gitea *hyperv1.Forge, operatorNamespace string, clients forgeClients) *netv1.NetworkPolicy {
	np := gitea.Spec.NetworkPolicy
	runners := forgeClientPeer(gitea, roleRunner, clients.runners)
	ingress, _ := ingressPeers(gitea)

	httpFrom := append([]netv1.NetworkPolicyPeer{}, ingress...)
	httpFrom = append(httpFrom, runners...)
	httpFrom = append(httpFrom, forgeClientPeer(gitea, roleWoodpecker, clients.woodpeckers)...)
	if operatorNamespace != "" {
		httpFrom = append(httpFrom, namespacePeer(operatorNamespace))
	}
	httpFrom = append(httpFrom, np.ClientsFrom...)
	rules := []netv1.NetworkPolicyIngressRule{{Ports: namedPort("http"), From: httpFrom}}

	if gitea.Spec.ExternalSSH {
		// The LoadBalancer's clients are outside the cluster: allow all.
		rules = append(rules, netv1.NetworkPolicyIngressRule{Ports: namedPort("ssh")})
	} else {
		sshFrom := append(append([]netv1.NetworkPolicyPeer{}, runners...), np.ClientsFrom...)
		if gatewaySSHEnabled(gitea) {
			// The Gateway's proxies forward SSH through the TCPRoute.
			sshFrom = append(sshFrom, ingress...)
		}
		// A rule with no peers admits everyone, so with none SSH has no
		// rule and admits no one.
		if len(sshFrom) > 0 {
			rules = append(rules, netv1.NetworkPolicyIngressRule{Ports: namedPort("ssh"), From: sshFrom})
		}
	}
	if gitea.Spec.Prometheus {
		// Gitea serves /metrics on its HTTP port, anvil on its own.
		rules = append(rules,
			netv1.NetworkPolicyIngressRule{Ports: namedPort("http"), From: metricsPeers(gitea)},
			netv1.NetworkPolicyIngressRule{Ports: namedPort(anvilMetricsPortName), From: metricsPeers(gitea)})
	}
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: gitea.Name, Namespace: gitea.Namespace, Labels: labels(gitea.Name)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: giteaPodSelector(gitea),
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress},
			Ingress:     rules,
		},
	}
}

// backendNetworkPolicy admits Gitea, the backend's own pods (replication)
// and the operator managing it to a database or cache, plus Prometheus on
// its metrics port. extra are further clients.
func backendNetworkPolicy(gitea *hyperv1.Forge, name string, pods map[string]string,
	operatorNamespace string, metricsPort int, extra ...netv1.NetworkPolicyPeer) *netv1.NetworkPolicy {
	gp := giteaPodSelector(gitea)
	operators := operatorPeers(gitea, operatorNamespace)
	from := make([]netv1.NetworkPolicyPeer, 0, 2+len(operators)+len(extra))
	from = append(from,
		netv1.NetworkPolicyPeer{PodSelector: &gp},
		netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: pods}},
	)
	from = append(from, operators...)
	from = append(from, extra...)
	rules := []netv1.NetworkPolicyIngressRule{{From: from}}
	if gitea.Spec.Prometheus {
		rules = append(rules, netv1.NetworkPolicyIngressRule{Ports: numberedPort(metricsPort), From: metricsPeers(gitea)})
	}
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: gitea.Namespace, Labels: labels(gitea.Name)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: pods},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress},
			Ingress:     rules,
		},
	}
}

// databasePods selects the Postgres pods of the instance's database.
func databasePods(gitea *hyperv1.Forge) (map[string]string, string) {
	if gitea.Spec.Postgres.Provider == "cnpg" {
		return map[string]string{"cnpg.io/cluster": gitea.Name + "-db"}, cnpgOperatorNamespace
	}
	return map[string]string{"cluster-name": gitea.Name + "-" + gitea.Name, "application": "spilo"}, zalandoOperatorNamespace
}

// desiredNetworkPolicies returns the policies for the instance, keyed by name.
// Disabled, it returns none.
func desiredNetworkPolicies(gitea *hyperv1.Forge, operatorNamespace string, clients forgeClients) map[string]*netv1.NetworkPolicy {
	out := map[string]*netv1.NetworkPolicy{}
	if gitea.Spec.NetworkPolicy == nil || !gitea.Spec.NetworkPolicy.Enabled {
		return out
	}
	add := func(p *netv1.NetworkPolicy) { out[p.Name] = p }
	add(giteaNetworkPolicy(gitea, operatorNamespace, clients))
	pods, opNS := databasePods(gitea)
	add(backendNetworkPolicy(gitea, gitea.Name+"-db", pods, opNS, postgresMetricsPort,
		forgeClientPeer(gitea, roleWoodpecker, clients.woodpeckers)...))
	if gitea.Spec.Valkey {
		add(backendNetworkPolicy(gitea, gitea.Name+"-valkey", map[string]string{
			"app.kubernetes.io/name":     "valkey",
			"app.kubernetes.io/instance": gitea.Name + "-valkey",
		}, valkeyOperatorNamespace, valkeyMetricsPort))
	}
	return out
}

// networkPolicyNames are every policy the operator may create for an
// instance, so disabled ones can be deleted.
func networkPolicyNames(gitea *hyperv1.Forge) []string {
	return []string{gitea.Name, gitea.Name + "-db", gitea.Name + "-valkey"}
}

// upsertNetworkPolicies creates or updates the instance's NetworkPolicies and
// deletes the ones it no longer wants (all of them when disabled).
func (r *ForgeReconciler) upsertNetworkPolicies(ctx context.Context, gitea *hyperv1.Forge) error {
	logger := log.FromContext(ctx)
	var clients forgeClients
	if np := gitea.Spec.NetworkPolicy; np != nil && np.Enabled && !clusterClientScope(gitea) {
		var err error
		if clients, err = forgeClientNamespaces(ctx, r.Client, gitea); err != nil {
			return err
		}
	}
	want := desiredNetworkPolicies(gitea, r.OperatorNamespace, clients)
	if np := gitea.Spec.NetworkPolicy; np != nil && np.Enabled {
		if _, ok := ingressPeers(gitea); !ok {
			if gitea.Spec.Gateway != nil {
				r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, "NetworkPolicyIngress", "Reconcile",
					"no default selector for the Gateway's proxies; set spec.networkPolicy.ingressFrom or the Gateway can't reach Gitea")
			} else {
				r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, "NetworkPolicyIngress", "Reconcile",
					"no default ingress controller selector for IngressClass %q; set spec.networkPolicy.ingressFrom or the Ingress can't reach Gitea",
					gitea.Spec.Ingress.ClassName)
			}
		}
	}
	for _, name := range networkPolicyNames(gitea) {
		key := types.NamespacedName{Name: name, Namespace: gitea.Namespace}
		existing := &netv1.NetworkPolicy{}
		err := r.Get(ctx, key, existing)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		found := err == nil
		desired, wanted := want[name]
		switch {
		case !wanted && found:
			// Only delete policies this instance owns.
			if metav1.IsControlledBy(existing, gitea) {
				if err := client.IgnoreNotFound(r.Delete(ctx, existing)); err != nil {
					return err
				}
				logger.Info("deleted network policy", "name", name)
			}
		case wanted && !found:
			if err := controllerutil.SetControllerReference(gitea, desired, r.Scheme); err != nil {
				return err
			}
			if err := r.Create(ctx, desired); err != nil {
				return err
			}
			r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Created", "NetworkPolicyCreate",
				"NetworkPolicy %s created", name)
		case wanted && found:
			if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
				continue
			}
			existing.Spec = desired.Spec
			if err := r.Update(ctx, existing); err != nil {
				return err
			}
			logger.Info("updated network policy", "name", name)
		}
	}
	return nil
}

// forgeClientNamespaces finds the namespaces of the Runners and
// Woodpeckers that work for gitea.
func forgeClientNamespaces(ctx context.Context, c client.Client, gitea *hyperv1.Forge) (forgeClients, error) {
	key := client.ObjectKeyFromObject(gitea)
	runners := &hyperv1.RunnerList{}
	if err := c.List(ctx, runners); err != nil {
		return forgeClients{}, err
	}
	runnerNS, err := namespacesOf(ctx, c, key, runners.Items, runnerForge)
	if err != nil {
		return forgeClients{}, err
	}
	wps := &hyperv1.WoodpeckerList{}
	if err := c.List(ctx, wps); err != nil {
		return forgeClients{}, err
	}
	wpNS, err := namespacesOf(ctx, c, key, wps.Items, woodpeckerForgeKey)
	if err != nil {
		return forgeClients{}, err
	}
	return forgeClients{runners: runnerNS, woodpeckers: wpNS}, nil
}

// namespacesOf are the sorted namespaces of the items that forgeOf says
// work for the Forge key.
func namespacesOf[T any, P interface {
	*T
	client.Object
}](ctx context.Context, c client.Client, key types.NamespacedName, items []T,
	forgeOf func(context.Context, client.Client, P) (types.NamespacedName, bool, error)) ([]string, error) {
	seen := map[string]bool{}
	for i := range items {
		obj := P(&items[i])
		forge, ok, err := forgeOf(ctx, c, obj)
		if err != nil {
			return nil, err
		}
		if ok && forge == key {
			seen[obj.GetNamespace()] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// woodpeckerForgeKey is the Forge a Woodpecker builds, read from its spec
// and its Org's, without building a client. ok is false for an Org that
// doesn't exist.
func woodpeckerForgeKey(ctx context.Context, c client.Client, wp *hyperv1.Woodpecker) (types.NamespacedName, bool, error) {
	if instance := wp.Spec.Instance; instance != nil {
		if instance.Connection != nil || instance.Name == "" {
			return types.NamespacedName{}, false, nil
		}
		return instanceKey(*instance, wp.Namespace), true, nil
	}
	if wp.Spec.Org == nil {
		return types.NamespacedName{}, false, nil
	}
	org := &hyperv1.Org{}
	if err := c.Get(ctx, woodpeckerOrgKey(wp), org); err != nil {
		return types.NamespacedName{}, false, client.IgnoreNotFound(err)
	}
	if org.Spec.Instance.Connection != nil || org.Spec.Instance.Name == "" {
		return types.NamespacedName{}, false, nil
	}
	return instanceKey(org.Spec.Instance, org.Namespace), true, nil
}

// forgeClientHandler maps a Runner, Woodpecker or Org to the Forge it
// works for, so the Forge's NetworkPolicies follow the namespaces of its
// clients. An update enqueues the Forge before and after it, so a client
// that moves to another Forge, or an Org pointed at another one, leaves the
// old Forge's policies too; deleting an Org reconciles its Forge, which
// then drops the Org's Runners and Woodpeckers.
func forgeClientHandler[P client.Object](c client.Client,
	forgeOf func(context.Context, client.Client, P) (types.NamespacedName, bool, error)) handler.EventHandler {
	enqueue := func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], objs ...client.Object) {
		for _, obj := range objs {
			o, ok := obj.(P)
			if !ok {
				continue
			}
			forge, ok, err := forgeOf(ctx, c, o)
			if err != nil {
				// Without the Forge, reconcile them all rather than leave
				// one's policies stale until something else touches it.
				log.FromContext(ctx).Error(err, "finding the Forge of a client; reconciling every Forge",
					"kind", fmt.Sprintf("%T", o), "name", o.GetName(), "namespace", o.GetNamespace())
				enqueueAllForges(ctx, c, q)
				continue
			}
			if !ok {
				continue
			}
			q.Add(reconcile.Request{NamespacedName: forge})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object)
		},
		GenericFunc: func(ctx context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object)
		},
	}
}

// enqueueAllForges queues every Forge, for when a client's Forge can't be
// told. A failing list is logged; the Forges' periodic requeues and the next
// event catch up.
func enqueueAllForges(ctx context.Context, c client.Client, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	forges := &hyperv1.ForgeList{}
	if err := c.List(ctx, forges); err != nil {
		log.FromContext(ctx).Error(err, "listing Forges")
		return
	}
	for i := range forges.Items {
		q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&forges.Items[i])})
	}
}

// orgForgeKey is the Forge an Org works in, read from its spec. ok is
// false for an Org that connects to a forge the operator doesn't deploy.
func orgForgeKey(_ context.Context, _ client.Client, org *hyperv1.Org) (types.NamespacedName, bool, error) {
	if org.Spec.Instance.Connection != nil || org.Spec.Instance.Name == "" {
		return types.NamespacedName{}, false, nil
	}
	return instanceKey(org.Spec.Instance, org.Namespace), true, nil
}
