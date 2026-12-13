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
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

// goProxy is a host an agent Runner's jobs may reach.
const goProxy = "proxy.golang.org"

var _ = Describe("Agent runners on Cilium", func() {
	ctx := context.Background()
	const name = "cilium-agents"
	runner := func(agent hyperspikeiov1.RunnerAgent) *hyperspikeiov1.Runner {
		return &hyperspikeiov1.Runner{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperspikeiov1.RunnerSpec{
				Org:     &hyperspikeiov1.OrgRef{Name: "platform"},
				Backend: hyperspikeiov1.RunnerBackendKubernetes,
				Labels:  []string{"agent:kubernetes://ghcr.io/acme/agent-tools:1.4"},
				Agent:   &agent,
			},
		}
	}
	forge := func() *hyperspikeiov1.Forge {
		f := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "cilium-forge", Namespace: "forge-system"}}
		f.Spec.Ingress.Host = "code.example.org"
		return f
	}
	// spec returns the policy's spec as JSON-shaped data.
	spec := func(u *unstructured.Unstructured) map[string]any {
		GinkgoHelper()
		b, err := json.Marshal(u.Object["spec"])
		Expect(err).NotTo(HaveOccurred())
		out := map[string]any{}
		Expect(json.Unmarshal(b, &out)).To(Succeed())
		return out
	}

	It("converts selectors to Cilium's namespace labels", func() {
		Expect(ciliumSelector(
			&metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: "ai"}},
			&metav1.LabelSelector{MatchLabels: map[string]string{"app": "gw"}},
		)).To(Equal(map[string]any{"matchLabels": map[string]any{ciliumNamespaceLabel: "ai", "app": "gw"}}))
		Expect(ciliumSelector(
			&metav1.LabelSelector{MatchLabels: map[string]string{"team": "ml"}}, nil,
		)).To(Equal(map[string]any{"matchLabels": map[string]any{ciliumNamespaceLabelPrefix + "team": "ml"}}))
		// Every namespace.
		Expect(ciliumSelector(&metav1.LabelSelector{}, nil)).To(Equal(map[string]any{"matchExpressions": []any{
			map[string]any{"key": ciliumNamespaceLabel, "operator": "Exists"}}}))
	})

	It("allows the forge and the listed hosts by name, and only their names and the cluster's through DNS", func() {
		r := runner(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{
			FQDNs: []hyperspikeiov1.EgressFQDN{{Host: goProxy}, {Host: "*.npmjs.org", Ports: []int32{443, 80}}},
			CIDRs: []string{"198.51.100.0/24"},
		}}).DeepCopy()
		f := forge()
		rules, unselectable := agentPeerRules(r, f, nil)
		Expect(unselectable).To(BeFalse())
		policy := agentCiliumPolicy(r, rules, agentForgeHosts(f, ""), "cluster.local")
		// Cilium's own CRD validates it.
		Expect(k8sClient.Create(ctx, policy.DeepCopy())).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy.DeepCopy()) })
		p := spec(policy)

		Expect(p["endpointSelector"]).To(Equal(map[string]any{"matchLabels": map[string]any{
			runnerNameLabel: name, runnerJobLabel: labelTrue}}))
		egress := p["egress"].([]any)
		dns := egress[0].(map[string]any)
		Expect(dns["toEndpoints"]).To(ConsistOf(map[string]any{"matchLabels": map[string]any{
			ciliumNamespaceLabel: "kube-system", "k8s:k8s-app": "kube-dns"}}))
		names := dns["toPorts"].([]any)[0].(map[string]any)["rules"].(map[string]any)["dns"]
		Expect(names).To(ContainElements(
			map[string]any{"matchPattern": "*.cluster.local"},
			map[string]any{"matchPattern": "*.*.*.*.*.*.cluster.local"},
			map[string]any{"matchName": "code.example.org"},
			map[string]any{"matchName": goProxy},
			map[string]any{"matchPattern": "*.npmjs.org"},
		))
		Expect(names).To(HaveLen(ciliumClusterDepth + 3))

		Expect(egress).To(ContainElements(
			// The forge's pods, in its namespace.
			HaveKeyWithValue("toEndpoints", ContainElement(HaveKeyWithValue("matchLabels",
				HaveKeyWithValue(ciliumNamespaceLabel, "forge-system")))),
			// The ingress controller's, for the external host.
			HaveKeyWithValue("toEndpoints", ContainElement(HaveKeyWithValue("matchLabels",
				HaveKeyWithValue(ciliumNamespaceLabel, nginxNamespace)))),
			HaveKeyWithValue("toCIDRSet", ConsistOf(map[string]any{"cidr": "198.51.100.0/24"})),
			map[string]any{
				"toFQDNs": []any{map[string]any{"matchName": "code.example.org"}},
				"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "443", "protocol": "TCP"}}}},
			},
			map[string]any{
				"toFQDNs": []any{map[string]any{"matchPattern": "*.npmjs.org"}},
				"toPorts": []any{map[string]any{"ports": []any{
					map[string]any{"port": "443", "protocol": "TCP"}, map[string]any{"port": "80", "protocol": "TCP"}}}},
			},
		))
	})

	It("names a forge the operator doesn't deploy by its URL", func() {
		Expect(agentForgeHosts(nil, "http://gitea.example.net:3000")).To(Equal([]forgeHost{{host: "gitea.example.net", port: 3000}}))
		Expect(agentForgeHosts(nil, "https://gitea.example.net")).To(Equal([]forgeHost{{host: "gitea.example.net", port: 443}}))
		Expect(agentForgeHosts(nil, "https://10.1.2.3")).To(BeEmpty())
	})

	Describe("the policy", func() {
		reconciler := func() *RunnerReconciler {
			return &RunnerReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
				cilium: new(true)}
		}
		key := types.NamespacedName{Name: name + "-jobs", Namespace: DEFAULT}
		AfterEach(func() {
			cleanup(ctx, runner(hyperspikeiov1.RunnerAgent{}))
			_ = k8sClient.Delete(ctx, newCiliumNetworkPolicy(key.Name, key.Namespace))
			_ = k8sClient.Delete(ctx, &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		})

		It("replaces the NetworkPolicy, and covers what a NetworkPolicy can't", func() {
			r := runner(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{
				FQDNs: []hyperspikeiov1.EgressFQDN{{Host: goProxy}}}})
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			// A NetworkPolicy written before Cilium was installed.
			np := agentJobsPolicy(r, nil)
			Expect(controllerutil.SetControllerReference(r, np, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, np)).To(Succeed())

			// A forge the operator doesn't deploy, which needs Cilium too.
			blocked, err := reconciler().syncAgentPolicy(ctx, r, nil, "https://gitea.example.net")
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).To(BeNil())

			cnp := newCiliumNetworkPolicy(key.Name, key.Namespace)
			Expect(k8sClient.Get(ctx, key, cnp)).To(Succeed())
			Expect(metav1.IsControlledBy(cnp, r)).To(BeTrue())
			Expect(spec(cnp)["egress"]).To(ContainElement(HaveKeyWithValue("toFQDNs",
				ConsistOf(map[string]any{"matchName": "gitea.example.net"}))))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &netv1.NetworkPolicy{}))).To(BeTrue())

			// Removing agent removes it.
			r.Spec.Agent = nil
			_, err = reconciler().syncAgentPolicy(ctx, r, nil, "https://gitea.example.net")
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, newCiliumNetworkPolicy(key.Name, key.Namespace)))).To(BeTrue())
		})
	})
})
