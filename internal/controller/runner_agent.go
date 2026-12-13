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
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch

// Reasons an agent Runner's sandbox can't be set up. While one holds, the
// Runner runs no runner pods.
const (
	// reasonCiliumRequired: the spec asks for egress a NetworkPolicy can't
	// express, such as a host name.
	reasonCiliumRequired = "CiliumRequired"
	// reasonRuntimeClassNotFound: agent.runtimeClassName doesn't exist.
	reasonRuntimeClassNotFound = "RuntimeClassNotFound"
	// reasonModelGatewayNotFound: the model gateway Service, or its port,
	// doesn't exist, or the operator can't read it.
	reasonModelGatewayNotFound = "ModelGatewayNotFound"
	// reasonModelGatewayInRunnerNamespace: the model gateway is where the
	// runner's ServiceAccount can exec into its pods and read its keys.
	reasonModelGatewayInRunnerNamespace = "ModelGatewayInRunnerNamespace"
)

const (
	// defaultAgentMaxDuration is agent.maxDurationMinutes when a client
	// sent the Runner without the CRD default.
	defaultAgentMaxDuration = 60
	// agentCachePort is the port an agent Runner's cache server listens
	// on. gitea-runner picks a random one by default, which a policy can't
	// name.
	agentCachePort = 8088
	// schemeHTTP is the scheme of a URL without TLS.
	schemeHTTP = "http"
	// modelGatewayEnv is the variable job pods find the model gateway's URL
	// in.
	modelGatewayEnv = "MODEL_GATEWAY_URL"
)

// Where cluster DNS runs: CoreDNS keeps the kube-dns label.
const (
	dnsNamespace = "kube-system"
	dnsPodLabel  = "k8s-app"
	dnsPodValue  = "kube-dns"
	dnsPort      = 53
)

// agentBlocked is why the cluster can't run an agent Runner's jobs as its
// spec asks.
type agentBlocked struct {
	reason  string
	message string
}

// runnerJobsPolicyName is the egress policy of an agent Runner's job pods.
func runnerJobsPolicyName(runner *hyperv1.Runner) string {
	return runner.Name + "-jobs"
}

// agentMaxDuration is how long an agent Runner's job pod may run.
func agentMaxDuration(agent *hyperv1.RunnerAgent) int32 {
	if agent.MaxDurationMinutes <= 0 {
		return defaultAgentMaxDuration
	}
	return agent.MaxDurationMinutes
}

// agentCacheOn reports whether an agent Runner runs gitea-runner's cache
// server, which is on unless config.cache.enabled turns it off.
func agentCacheOn(runner *hyperv1.Runner) bool {
	cfg := runner.Spec.Config
	return cfg == nil || cfg.Cache == nil || cfg.Cache.Enabled == nil || *cfg.Cache.Enabled
}

// agentCachePortOf is the cache server's port: config.cache.port, or the
// one the operator pins.
func agentCachePortOf(runner *hyperv1.Runner) int32 {
	if cfg := runner.Spec.Config; cfg != nil && cfg.Cache != nil && cfg.Cache.Port != nil && *cfg.Cache.Port != 0 {
		return *cfg.Cache.Port
	}
	return agentCachePort
}

// modelGatewayKey is the model gateway Service.
func modelGatewayKey(runner *hyperv1.Runner) (types.NamespacedName, bool) {
	gw := runner.Spec.Agent.Egress.ModelGateway
	if gw == nil {
		return types.NamespacedName{}, false
	}
	ns := gw.Namespace
	if ns == "" {
		ns = runner.Namespace
	}
	return types.NamespacedName{Name: gw.Name, Namespace: ns}, true
}

// modelGatewayURL is the URL job pods reach the model gateway at.
func modelGatewayURL(runner *hyperv1.Runner) string {
	key, ok := modelGatewayKey(runner)
	if !ok {
		return ""
	}
	gw := runner.Spec.Agent.Egress.ModelGateway
	scheme := gw.Scheme
	if scheme == "" {
		scheme = schemeHTTP
	}
	return fmt.Sprintf("%s://%s.%s.svc:%d", scheme, key.Name, key.Namespace, gw.Port)
}

// agentPodTemplate is what an agent Runner adds to gitea-runner's job pod
// template: the RuntimeClass, the deadline, no Kubernetes credentials or
// other Services' addresses, and the model gateway's URL.
func agentPodTemplate(runner *hyperv1.Runner) map[string]any {
	agent := runner.Spec.Agent
	spec := map[string]any{
		"activeDeadlineSeconds":        int64(agentMaxDuration(agent)) * 60,
		"automountServiceAccountToken": false,
		"enableServiceLinks":           false,
	}
	if agent.RuntimeClassName != "" {
		spec["runtimeClassName"] = agent.RuntimeClassName
	}
	if url := modelGatewayURL(runner); url != "" {
		spec["containers"] = []any{map[string]any{
			"name": "job",
			"env":  []any{map[string]any{"name": modelGatewayEnv, "value": url}},
		}}
	}
	return spec
}

// agentJobTimeoutMinutes is gitea-runner's job timeout on an agent Runner:
// a minute under the pod's deadline, so the runner cancels and reports the
// job before the kubelet kills the pod, or config.timeoutMinutes if that
// is shorter.
func agentJobTimeoutMinutes(runner *hyperv1.Runner) int32 {
	limit := agentMaxDuration(runner.Spec.Agent) - 1
	if cfg := runner.Spec.Config; cfg != nil && cfg.TimeoutMinutes != nil && *cfg.TimeoutMinutes < limit {
		return *cfg.TimeoutMinutes
	}
	return limit
}

// agentPeerRules are the destinations an agent Runner's job pods may reach
// that a NetworkPolicy can select, besides cluster DNS: the forge's pods,
// the ingress controller in front of it, the model gateway's pods, the
// runner pods' cache server and the CIDRs. forge is the Forge the runners
// register with, nil for any other. unselectable reports a Forge behind a
// Gateway whose proxies nothing selects.
func agentPeerRules(runner *hyperv1.Runner, forge *hyperv1.Forge, gateway *corev1.Service) (
	rules []netv1.NetworkPolicyEgressRule, unselectable bool) {
	tcp := corev1.ProtocolTCP
	if forge != nil {
		rules = append(rules, netv1.NetworkPolicyEgressRule{
			To: []netv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: forge.Namespace}},
				PodSelector:       new(giteaPodSelector(forge)),
			}},
			Ports: append(namedPort("http"), namedPort("ssh")...),
		})
		// Jobs reach the forge at its ROOT_URL, the external host, which
		// the cluster routes to the ingress controller's pods.
		if forge.Spec.NetworkPolicy == nil {
			forge = forge.DeepCopy()
			forge.Spec.NetworkPolicy = &hyperv1.NetworkPolicySpec{}
		}
		switch peers, ok := ingressPeers(forge); {
		case forge.Spec.Gateway != nil && !ok:
			unselectable = true
		case ok && (forge.Spec.Ingress.Host != "" || forge.Spec.Gateway != nil):
			rules = append(rules, netv1.NetworkPolicyEgressRule{To: peers})
		}
	}

	if gateway != nil {
		gw := runner.Spec.Agent.Egress.ModelGateway
		i := slices.IndexFunc(gateway.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == gw.Port })
		port := gateway.Spec.Ports[i]
		target := port.TargetPort
		if target.IntVal == 0 && target.StrVal == "" {
			target = intstr.FromInt32(port.Port)
		}
		proto := port.Protocol
		if proto == "" {
			proto = corev1.ProtocolTCP
		}
		rules = append(rules, netv1.NetworkPolicyEgressRule{
			To: []netv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: gateway.Namespace}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: gateway.Spec.Selector},
			}},
			Ports: []netv1.NetworkPolicyPort{{Protocol: &proto, Port: &target}},
		})
	}

	if agentCacheOn(runner) {
		cache := intstr.FromInt32(agentCachePortOf(runner))
		rules = append(rules, netv1.NetworkPolicyEgressRule{
			To:    []netv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: labels(runner.Name)}}},
			Ports: []netv1.NetworkPolicyPort{{Protocol: &tcp, Port: &cache}},
		})
	}

	if cidrs := runner.Spec.Agent.Egress.CIDRs; len(cidrs) > 0 {
		peers := make([]netv1.NetworkPolicyPeer, 0, len(cidrs))
		for _, c := range cidrs {
			peers = append(peers, netv1.NetworkPolicyPeer{IPBlock: &netv1.IPBlock{CIDR: c}})
		}
		rules = append(rules, netv1.NetworkPolicyEgressRule{To: peers})
	}
	return rules, unselectable
}

// agentEgressRules are an agent Runner's job pods' egress as NetworkPolicy
// rules, or why a NetworkPolicy can't express it: host names need Cilium.
func agentEgressRules(runner *hyperv1.Runner, forge *hyperv1.Forge, gateway *corev1.Service) (
	[]netv1.NetworkPolicyEgressRule, *agentBlocked) {
	if len(runner.Spec.Agent.Egress.FQDNs) > 0 {
		return nil, &agentBlocked{reasonCiliumRequired,
			"agent.egress.fqdns needs Cilium, which can allow host names; a NetworkPolicy can't"}
	}
	if forge == nil {
		return nil, &agentBlocked{reasonCiliumRequired,
			"the runners register with a forge the operator doesn't deploy, which a NetworkPolicy can only " +
				"allow by host name; that needs Cilium"}
	}
	peers, unselectable := agentPeerRules(runner, forge, gateway)
	if unselectable {
		return nil, &agentBlocked{reasonCiliumRequired, fmt.Sprintf(
			"jobs reach forge %s through its Gateway, whose proxies a NetworkPolicy can't select: set "+
				"spec.networkPolicy.ingressFrom on the Forge, or use Cilium to allow its host name", forge.Name)}
	}
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(dnsPort)
	return append([]netv1.NetworkPolicyEgressRule{{
		To: []netv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: dnsNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{dnsPodLabel: dnsPodValue}},
		}},
		Ports: []netv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
	}}, peers...), nil
}

// agentJobsPolicy is the egress NetworkPolicy of an agent Runner's job pods.
func agentJobsPolicy(runner *hyperv1.Runner, rules []netv1.NetworkPolicyEgressRule) *netv1.NetworkPolicy {
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: runnerJobsPolicyName(runner), Namespace: runner.Namespace},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				runnerNameLabel: runner.Name,
				runnerJobLabel:  labelTrue,
			}},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
}

// checkAgent reports what in the cluster an agent Runner's spec names and
// is missing: its RuntimeClass, or its model gateway. gateway is the model
// gateway Service, nil when there is none.
func (r *RunnerReconciler) checkAgent(ctx context.Context, runner *hyperv1.Runner) (*corev1.Service, *agentBlocked, error) {
	agent := runner.Spec.Agent
	if agent.RuntimeClassName != "" {
		rc := &nodev1.RuntimeClass{}
		err := r.Get(ctx, types.NamespacedName{Name: agent.RuntimeClassName}, rc)
		if apierrors.IsNotFound(err) {
			return nil, &agentBlocked{reasonRuntimeClassNotFound,
				fmt.Sprintf("RuntimeClass %q doesn't exist", agent.RuntimeClassName)}, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading RuntimeClass %s: %w", agent.RuntimeClassName, err)
		}
	}
	key, ok := modelGatewayKey(runner)
	if !ok {
		return nil, nil, nil
	}
	if key.Namespace == runner.Namespace {
		return nil, &agentBlocked{reasonModelGatewayInRunnerNamespace, fmt.Sprintf(
			"the model gateway %s is in the Runner's namespace, where the runner can exec into its pods and read "+
				"its keys; run it in another namespace", key)}, nil
	}
	svc := &corev1.Service{}
	if err := r.Get(ctx, key, svc); err != nil {
		// A namespace the operator doesn't watch can't be read either.
		log.FromContext(ctx).V(1).Info("reading the model gateway", "service", key, "error", err.Error())
		return nil, &agentBlocked{reasonModelGatewayNotFound, fmt.Sprintf(
			"the model gateway Service %s can't be read: %v", key, err)}, nil
	}
	port := agent.Egress.ModelGateway.Port
	if !slices.ContainsFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == port }) {
		return nil, &agentBlocked{reasonModelGatewayNotFound,
			fmt.Sprintf("the model gateway Service %s has no port %d", key, port)}, nil
	}
	if len(svc.Spec.Selector) == 0 {
		return nil, &agentBlocked{reasonModelGatewayNotFound, fmt.Sprintf(
			"the model gateway Service %s has no selector, so its pods can't be allowed", key)}, nil
	}
	return svc, nil, nil
}

// syncAgentPolicy writes the egress policy of an agent Runner's job pods,
// or removes it from a Runner without agent. It runs before the runner
// config with the agent's pod template is written and before any runner
// pod is started, so no job pod runs without its policy. On Cilium the
// policy is a CiliumNetworkPolicy, which can allow host names and filter
// DNS; elsewhere a NetworkPolicy. forge is the Forge the runners register
// with, nil for any other, which runnerURL then names. A non-nil
// agentBlocked means the policy couldn't be set up, and the Runner must
// run no runner pods.
func (r *RunnerReconciler) syncAgentPolicy(ctx context.Context, runner *hyperv1.Runner, forge *hyperv1.Forge,
	runnerURL string) (*agentBlocked, error) {
	name := runnerJobsPolicyName(runner)
	np := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: runner.Namespace}}
	cilium := r.ciliumServed()
	pruneCilium := func() error {
		if !cilium {
			return nil
		}
		return r.pruneRunnerObject(ctx, runner, newCiliumNetworkPolicy(name, runner.Namespace))
	}
	if runner.Spec.Agent == nil {
		if err := r.pruneRunnerObject(ctx, runner, np); err != nil {
			return nil, err
		}
		return nil, pruneCilium()
	}
	gateway, blocked, err := r.checkAgent(ctx, runner)
	if err != nil || blocked != nil {
		return blocked, err
	}

	if cilium {
		rules, _ := agentPeerRules(runner, forge, gateway)
		want := agentCiliumPolicy(runner, rules, agentForgeHosts(forge, runnerURL), agentClusterDomain(forge))
		cnp := newCiliumNetworkPolicy(name, runner.Namespace)
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cnp, func() error {
			if cnp.GetResourceVersion() != "" && !metav1.IsControlledBy(cnp, runner) {
				return fmt.Errorf("CiliumNetworkPolicy %s exists and doesn't belong to the Runner", name)
			}
			cnp.SetLabels(labels(runner.Name))
			cnp.Object["spec"] = want.Object["spec"]
			return controllerutil.SetControllerReference(runner, cnp, r.Scheme)
		}); err != nil {
			return nil, fmt.Errorf("job egress CiliumNetworkPolicy: %w", err)
		}
		// Only now that the Cilium policy is in place.
		return nil, r.pruneRunnerObject(ctx, runner, np)
	}

	rules, blocked := agentEgressRules(runner, forge, gateway)
	if blocked != nil {
		return blocked, nil
	}
	want := agentJobsPolicy(runner, rules)
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		if !np.CreationTimestamp.IsZero() && !metav1.IsControlledBy(np, runner) {
			return fmt.Errorf("NetworkPolicy %s exists and doesn't belong to the Runner", np.Name)
		}
		np.Labels = labels(runner.Name)
		np.Spec = want.Spec
		return controllerutil.SetControllerReference(runner, np, r.Scheme)
	}); err != nil {
		return nil, fmt.Errorf("job egress NetworkPolicy: %w", err)
	}
	return nil, pruneCilium()
}

// ciliumServed reports whether the cluster serves CiliumNetworkPolicies.
func (r *RunnerReconciler) ciliumServed() bool {
	if r.cilium != nil {
		return *r.cilium
	}
	return kindServed(r.RESTMapper(), ciliumNetworkPolicyGVK)
}

// holdAgentRunner stops a Persistent agent Runner's runner pods, whose
// jobs the cluster can't sandbox as asked. An Ephemeral Runner starts no
// new ones while it is held.
func (r *RunnerReconciler) holdAgentRunner(ctx context.Context, runner *hyperv1.Runner) error {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Name: runner.Name, Namespace: runner.Namespace}, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(sts, runner) || (sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0) {
		return nil
	}
	patch := client.MergeFrom(sts.DeepCopy())
	sts.Spec.Replicas = new(int32(0))
	return r.Patch(ctx, sts, patch)
}

// markAgentBlocked holds an agent Runner and reports why. It waits for the
// spec, the RuntimeClass or the gateway Service to change, which are
// watched.
func (r *RunnerReconciler) markAgentBlocked(ctx context.Context, runner *hyperv1.Runner, b *agentBlocked) error {
	markCondition(runner, &runner.Status.Conditions, conditionReady, metav1.ConditionFalse, b.reason, b.message)
	return r.holdAgentRunner(ctx, runner)
}

// Fields indexing agent Runners by what they wait on.
const (
	runnerGatewayField      = ".spec.agent.egress.modelGateway"
	runnerRuntimeClassField = ".spec.agent.runtimeClassName"
)

func runnerGatewayRefs(obj client.Object) []string {
	runner, ok := obj.(*hyperv1.Runner)
	if !ok || runner.Spec.Agent == nil {
		return nil
	}
	if key, ok := modelGatewayKey(runner); ok {
		return []string{key.String()}
	}
	return nil
}

func runnerRuntimeClassRefs(obj client.Object) []string {
	runner, ok := obj.(*hyperv1.Runner)
	if !ok || runner.Spec.Agent == nil || runner.Spec.Agent.RuntimeClassName == "" {
		return nil
	}
	return []string{runner.Spec.Agent.RuntimeClassName}
}

// runnersReferencing maps an object to the Runners whose field index
// holds key(obj).
func runnersReferencing(c client.Reader, field string, key func(client.Object) string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		runners := &hyperv1.RunnerList{}
		if err := c.List(ctx, runners, client.MatchingFields{field: key(obj)}); err != nil {
			log.FromContext(ctx).Error(err, "listing agent Runners", "field", field, "object", key(obj))
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(runners.Items))
		for i := range runners.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&runners.Items[i])})
		}
		return reqs
	}
}
