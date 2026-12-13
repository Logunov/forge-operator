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
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;list;watch;create;update;patch;delete

// ciliumNetworkPolicyGVK is Cilium's namespaced policy, which can allow
// host names and filter DNS.
var ciliumNetworkPolicyGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}

// Labels Cilium gives every endpoint, for selecting pods by namespace.
const (
	ciliumNamespaceLabel       = "k8s:io.kubernetes.pod.namespace"
	ciliumNamespaceLabelPrefix = "k8s:io.cilium.k8s.namespace.labels."
)

// ciliumClusterDepth is how many labels in front of the cluster domain the
// DNS rule allows. A pattern's "*" may match a single label, and a search
// path expands a Service's name to as many as five, such as
// gw.ai.svc.agents.svc.cluster.local.
const ciliumClusterDepth = 6

// defaultFQDNPort is the port an egress host is reached at by default.
const defaultFQDNPort = 443

// newCiliumNetworkPolicy is an empty CiliumNetworkPolicy object.
func newCiliumNetworkPolicy(name, namespace string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ciliumNetworkPolicyGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	return u
}

// ciliumSelector converts a Kubernetes label selector of pods, and one of
// their namespaces, into a Cilium endpoint selector. A nil namespace
// selector means the policy's own namespace, as in a NetworkPolicy; an
// empty one, every namespace.
func ciliumSelector(namespaces, pods *metav1.LabelSelector) map[string]any {
	labels := map[string]any{}
	var exprs []any
	add := func(sel *metav1.LabelSelector, key func(string) string) {
		if sel == nil {
			return
		}
		for k, v := range sel.MatchLabels {
			labels[key(k)] = v
		}
		for _, e := range sel.MatchExpressions {
			expr := map[string]any{"key": key(e.Key), "operator": string(e.Operator)}
			if len(e.Values) > 0 {
				values := make([]any, len(e.Values))
				for i, v := range e.Values {
					values[i] = v
				}
				expr["values"] = values
			}
			exprs = append(exprs, expr)
		}
	}
	add(pods, func(k string) string { return k })
	add(namespaces, func(k string) string {
		if k == namespaceNameLabel {
			return ciliumNamespaceLabel
		}
		return ciliumNamespaceLabelPrefix + k
	})
	if namespaces != nil && len(namespaces.MatchLabels) == 0 && len(namespaces.MatchExpressions) == 0 {
		exprs = append(exprs, map[string]any{"key": ciliumNamespaceLabel, "operator": string(metav1.LabelSelectorOpExists)})
	}
	sel := map[string]any{}
	if len(labels) > 0 {
		sel["matchLabels"] = labels
	}
	if len(exprs) > 0 {
		sel["matchExpressions"] = exprs
	}
	return sel
}

// ciliumPorts converts NetworkPolicy ports into a Cilium toPorts entry.
func ciliumPorts(ports []netv1.NetworkPolicyPort) []any {
	out := make([]any, 0, len(ports))
	for _, p := range ports {
		proto := string(corev1.ProtocolTCP)
		if p.Protocol != nil {
			proto = string(*p.Protocol)
		}
		out = append(out, map[string]any{"port": p.Port.String(), "protocol": proto})
	}
	return []any{map[string]any{"ports": out}}
}

// ciliumRules converts NetworkPolicy egress rules into Cilium egress
// rules: a peer with an IP block becomes toCIDRSet, any other toEndpoints.
func ciliumRules(rules []netv1.NetworkPolicyEgressRule) []any {
	out := make([]any, 0, len(rules))
	for _, r := range rules {
		var endpoints, cidrs []any
		for _, p := range r.To {
			if p.IPBlock != nil {
				c := map[string]any{"cidr": p.IPBlock.CIDR}
				if len(p.IPBlock.Except) > 0 {
					except := make([]any, len(p.IPBlock.Except))
					for i, e := range p.IPBlock.Except {
						except[i] = e
					}
					c["except"] = except
				}
				cidrs = append(cidrs, c)
				continue
			}
			endpoints = append(endpoints, ciliumSelector(p.NamespaceSelector, p.PodSelector))
		}
		for _, to := range []struct {
			key   string
			peers []any
		}{{"toEndpoints", endpoints}, {"toCIDRSet", cidrs}} {
			if len(to.peers) == 0 {
				continue
			}
			rule := map[string]any{to.key: to.peers}
			if len(r.Ports) > 0 {
				rule["toPorts"] = ciliumPorts(r.Ports)
			}
			out = append(out, rule)
		}
	}
	return out
}

// forgeHost is a host and port job pods reach the forge at by name.
type forgeHost struct {
	host string
	port int32
}

// urlHost is the host and port of a URL, with the scheme's default port.
func urlHost(raw string) (forgeHost, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return forgeHost{}, false
	}
	port := int32(defaultFQDNPort)
	if u.Scheme == schemeHTTP {
		port = 80
	}
	if p, err := strconv.ParseInt(u.Port(), 10, 32); err == nil {
		port = int32(p)
	}
	return forgeHost{host: u.Hostname(), port: port}, true
}

// agentForgeHosts are where job pods reach the forge by name: its
// ROOT_URL, which actions/checkout and agent tools use, and for a forge the
// operator doesn't deploy, the URL the runners register at.
func agentForgeHosts(forge *hyperv1.Forge, runnerURL string) []forgeHost {
	var hosts []forgeHost
	if forge != nil {
		hosts = append(hosts, forgeHost{host: externalHost(forge), port: defaultFQDNPort})
	} else if h, ok := urlHost(runnerURL); ok {
		hosts = append(hosts, h)
	}
	// An IP address is no name to resolve; a CIDR rule covers it.
	return slices.DeleteFunc(hosts, func(h forgeHost) bool { return net.ParseIP(h.host) != nil })
}

// agentClusterDomain is the domain the cluster's Services resolve under:
// the Forge's spec.clusterDomain, $CLUSTER_DOMAIN or cluster.local.
func agentClusterDomain(forge *hyperv1.Forge) string {
	if forge != nil && forge.Spec.ClusterDomain != "" {
		return forge.Spec.ClusterDomain
	}
	if d := os.Getenv("CLUSTER_DOMAIN"); d != "" {
		return d
	}
	return "cluster.local"
}

// fqdnSelector is Cilium's selector for a host name, or a pattern when it
// has a "*".
func fqdnSelector(host string) map[string]any {
	host = strings.TrimSuffix(host, ".")
	if strings.Contains(host, "*") {
		return map[string]any{"matchPattern": host}
	}
	return map[string]any{"matchName": host}
}

// agentCiliumPolicy is the CiliumNetworkPolicy of an agent Runner's job
// pods: the NetworkPolicy's destinations, plus host names, and a DNS rule
// that lets cluster DNS answer only for the cluster's names, the forge's
// and the hosts listed, so a job can't send data out through DNS queries.
// rules are the NetworkPolicy's rules without the DNS one, which this
// replaces.
func agentCiliumPolicy(runner *hyperv1.Runner, rules []netv1.NetworkPolicyEgressRule, hosts []forgeHost,
	clusterDomain string) *unstructured.Unstructured {
	tcp := string(corev1.ProtocolTCP)
	var names []any
	for depth := 1; depth <= ciliumClusterDepth; depth++ {
		names = append(names, map[string]any{"matchPattern": strings.Repeat("*.", depth) + clusterDomain})
	}
	fqdnRules := make([]any, 0, len(hosts)+len(runner.Spec.Agent.Egress.FQDNs))
	for _, h := range hosts {
		names = append(names, fqdnSelector(h.host))
		fqdnRules = append(fqdnRules, map[string]any{
			"toFQDNs": []any{fqdnSelector(h.host)},
			"toPorts": []any{map[string]any{"ports": []any{
				map[string]any{"port": strconv.Itoa(int(h.port)), "protocol": tcp}}}},
		})
	}
	for _, f := range runner.Spec.Agent.Egress.FQDNs {
		names = append(names, fqdnSelector(f.Host))
		ports := f.Ports
		if len(ports) == 0 {
			ports = []int32{defaultFQDNPort}
		}
		toPorts := make([]any, 0, len(ports))
		for _, p := range ports {
			toPorts = append(toPorts, map[string]any{"port": strconv.Itoa(int(p)), "protocol": tcp})
		}
		fqdnRules = append(fqdnRules, map[string]any{
			"toFQDNs": []any{fqdnSelector(f.Host)},
			"toPorts": []any{map[string]any{"ports": toPorts}},
		})
	}

	peers := ciliumRules(rules)
	egress := make([]any, 0, 1+len(peers)+len(fqdnRules))
	egress = append(egress, map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
			ciliumNamespaceLabel: dnsNamespace,
			"k8s:" + dnsPodLabel: dnsPodValue,
		}}},
		"toPorts": []any{map[string]any{
			"ports": []any{map[string]any{"port": strconv.Itoa(dnsPort), "protocol": "ANY"}},
			"rules": map[string]any{"dns": names},
		}},
	})
	egress = append(egress, peers...)
	egress = append(egress, fqdnRules...)

	np := newCiliumNetworkPolicy(runnerJobsPolicyName(runner), runner.Namespace)
	np.Object["spec"] = map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{
			runnerNameLabel: runner.Name,
			runnerJobLabel:  labelTrue,
		}},
		"egress": egress,
	}
	return np
}
