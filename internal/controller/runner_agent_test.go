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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("Agent runners", func() {
	ctx := context.Background()
	const (
		name      = "agents"
		gatewayNS = "ai"
		image     = "agent:kubernetes://ghcr.io/acme/agent-tools:1.4"
	)
	const (
		gvisor    = "gvisor"
		forgeNS   = "forge-system"
		forgeHost = "agents.example.net"
	)
	key := types.NamespacedName{Name: name, Namespace: DEFAULT}
	forgeKey := types.NamespacedName{Name: "agent-forge", Namespace: forgeNS}
	agentSpec := func(agent hyperspikeiov1.RunnerAgent) hyperspikeiov1.RunnerSpec {
		return hyperspikeiov1.RunnerSpec{
			Org:     &hyperspikeiov1.OrgRef{Name: "platform"},
			Backend: hyperspikeiov1.RunnerBackendKubernetes,
			Labels:  []string{image},
			Agent:   &agent,
		}
	}
	runner := func(spec hyperspikeiov1.RunnerSpec) *hyperspikeiov1.Runner {
		return &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}, Spec: spec}
	}
	gatewayRef := &hyperspikeiov1.ServicePortRef{Name: "agentgateway", Namespace: gatewayNS, Port: 8080}
	gateway := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "agentgateway", Namespace: gatewayNS},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "agentgateway"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromString("proxy")}},
		},
	}
	forge := func() *hyperspikeiov1.Forge {
		return &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: forgeKey.Name, Namespace: forgeKey.Namespace}}
	}
	// reconciler writes NetworkPolicies, though envtest serves a stand-in
	// for Cilium's CRD.
	reconciler := func() *RunnerReconciler {
		return &RunnerReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
			cilium: new(false)}
	}

	Describe("validation", func() {
		AfterEach(func() { cleanup(ctx, runner(hyperspikeiov1.RunnerSpec{})) })

		It("needs the Kubernetes backend", func() {
			spec := agentSpec(hyperspikeiov1.RunnerAgent{})
			spec.Backend = hyperspikeiov1.RunnerBackendDocker
			spec.Labels = []string{"ubuntu:docker://node:20"}
			Expect(k8sClient.Create(ctx, runner(spec))).To(MatchError(ContainSubstring("agent needs backend Kubernetes")))
		})

		It("keeps the job timeout within the pod's deadline", func() {
			spec := agentSpec(hyperspikeiov1.RunnerAgent{MaxDurationMinutes: 30})
			spec.Config = &hyperspikeiov1.RunnerConfig{TimeoutMinutes: new(int32(45))}
			Expect(k8sClient.Create(ctx, runner(spec))).To(
				MatchError(ContainSubstring("config.timeoutMinutes can't exceed agent.maxDurationMinutes")))
			spec.Agent.MaxDurationMinutes = 0 // the default, 60
			r := runner(spec)
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			Expect(r.Spec.Agent.MaxDurationMinutes).To(BeEquivalentTo(60))
		})

		It("refuses a CIDR that isn't one, and a host that isn't one", func() {
			spec := agentSpec(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{CIDRs: []string{"10.0.0.1"}}})
			Expect(k8sClient.Create(ctx, runner(spec))).To(MatchError(ContainSubstring("must be a CIDR")))
			spec = agentSpec(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{
				FQDNs: []hyperspikeiov1.EgressFQDN{{Host: goProxy}}}})
			Expect(k8sClient.Create(ctx, runner(spec))).To(Succeed())
			cleanup(ctx, runner(spec))
			spec.Agent.Egress.FQDNs[0].Host = "proxy golang org"
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, runner(spec)))).To(BeTrue())
		})
	})

	Describe("job pod template", func() {
		parse := func(r *hyperspikeiov1.Runner) map[string]any {
			GinkgoHelper()
			cfg, err := runnerConfigYAML(r, forgeKey, false)
			Expect(err).NotTo(HaveOccurred())
			out := map[string]any{}
			Expect(yaml.Unmarshal([]byte(cfg), &out)).To(Succeed())
			return out
		}

		It("sandboxes job pods and gives them the gateway's URL", func() {
			r := runner(agentSpec(hyperspikeiov1.RunnerAgent{
				RuntimeClassName: gvisor, MaxDurationMinutes: 30,
				Egress: hyperspikeiov1.RunnerAgentEgress{ModelGateway: gatewayRef},
			}))
			out := parse(r)
			tmpl := out["kubernetes"].(map[string]any)["pod_template"].(map[string]any)
			spec, err := json.Marshal(tmpl["spec"])
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(MatchJSON(`{
				"runtimeClassName": "gvisor",
				"activeDeadlineSeconds": 1800,
				"automountServiceAccountToken": false,
				"enableServiceLinks": false,
				"containers": [{"name": "job", "env": [{"name": "MODEL_GATEWAY_URL", "value": "http://agentgateway.ai.svc:8080"}]}]
			}`))
			// gitea-runner gives up a minute before the kubelet does.
			Expect(out).To(HaveKeyWithValue("runner", HaveKeyWithValue("timeout", "29m0s")))
			// The cache server's port is pinned, for the egress policy.
			Expect(out).To(HaveKeyWithValue("cache", HaveKeyWithValue("port", float64(agentCachePort))))
		})

		It("keeps a shorter job timeout, and no cache port when the cache is off", func() {
			spec := agentSpec(hyperspikeiov1.RunnerAgent{MaxDurationMinutes: 60})
			spec.Config = &hyperspikeiov1.RunnerConfig{TimeoutMinutes: new(int32(20)),
				Cache: &hyperspikeiov1.RunnerCacheConfig{Enabled: new(false)}}
			out := parse(runner(spec))
			Expect(out).To(HaveKeyWithValue("runner", HaveKeyWithValue("timeout", "20m0s")))
			Expect(out).To(HaveKeyWithValue("cache", Not(HaveKey("port"))))
			Expect(out).To(HaveKeyWithValue("kubernetes", HaveKeyWithValue("pod_template",
				HaveKeyWithValue("spec", Not(HaveKey("containers"))))))
		})
	})

	Describe("egress rules", func() {
		It("allow DNS, the forge, the gateway's pods, the runner's cache and the CIDRs, and nothing else", func() {
			r := runner(agentSpec(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{
				ModelGateway: gatewayRef, CIDRs: []string{"203.0.113.0/24"},
			}}))
			rules, blocked := agentEgressRules(r, forge(), gateway)
			Expect(blocked).To(BeNil())
			Expect(rules).To(HaveLen(5))
			Expect(rules[0].To[0].PodSelector.MatchLabels).To(HaveKeyWithValue("k8s-app", "kube-dns"))
			Expect(rules[0].Ports).To(HaveLen(2))
			Expect(rules[1].To[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue(namespaceNameLabel, forgeNS))
			Expect(rules[1].To[0].PodSelector.MatchLabels).To(Equal(labels(forgeKey.Name)))
			Expect(rules[2].To[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue(namespaceNameLabel, gatewayNS))
			Expect(rules[2].To[0].PodSelector.MatchLabels).To(Equal(gateway.Spec.Selector))
			Expect(*rules[2].Ports[0].Port).To(Equal(intstr.FromString("proxy")))
			Expect(rules[3].To[0].PodSelector.MatchLabels).To(Equal(labels(name)))
			Expect(rules[3].To[0].NamespaceSelector).To(BeNil(), "the runner pods are in the job pods' namespace")
			Expect(rules[4].To[0].IPBlock.CIDR).To(Equal("203.0.113.0/24"))
		})

		It("allow the ingress controller when jobs reach the forge through an Ingress", func() {
			f := forge()
			f.Spec.Ingress.Host = forgeHost
			rules, blocked := agentEgressRules(runner(agentSpec(hyperspikeiov1.RunnerAgent{})), f, nil)
			Expect(blocked).To(BeNil())
			Expect(rules).To(ContainElement(HaveField("To", ConsistOf(namespacePeer(nginxNamespace)))))
		})

		DescribeTable("need Cilium for what a NetworkPolicy can't express",
			func(egress hyperspikeiov1.RunnerAgentEgress, f func() *hyperspikeiov1.Forge, want string) {
				var forge *hyperspikeiov1.Forge
				if f != nil {
					forge = f()
				}
				_, blocked := agentEgressRules(runner(agentSpec(hyperspikeiov1.RunnerAgent{Egress: egress})), forge, nil)
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.reason).To(Equal(reasonCiliumRequired))
				Expect(blocked.message).To(ContainSubstring(want))
			},
			Entry("host names", hyperspikeiov1.RunnerAgentEgress{
				FQDNs: []hyperspikeiov1.EgressFQDN{{Host: goProxy}}}, forge, "fqdns"),
			Entry("a forge the operator doesn't deploy", hyperspikeiov1.RunnerAgentEgress{}, nil, "doesn't deploy"),
			Entry("a forge behind a Gateway", hyperspikeiov1.RunnerAgentEgress{}, func() *hyperspikeiov1.Forge {
				f := forge()
				f.Spec.Gateway = &hyperspikeiov1.GatewaySpec{Host: forgeHost}
				return f
			}, "Gateway"),
		)
	})

	Describe("the egress policy", func() {
		BeforeEach(func() {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gatewayNS}}
			if err := k8sClient.Create(ctx, ns); err != nil {
				Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
			}
		})
		AfterEach(func() {
			cleanup(ctx, runner(hyperspikeiov1.RunnerSpec{}))
			_ = k8sClient.Delete(ctx, &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name + "-jobs", Namespace: DEFAULT}})
			_ = k8sClient.Delete(ctx, gateway.DeepCopy())
			_ = k8sClient.Delete(ctx, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: gvisor}})
		})
		create := func(agent hyperspikeiov1.RunnerAgent) *hyperspikeiov1.Runner {
			GinkgoHelper()
			r := runner(agentSpec(agent))
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			return r
		}

		DescribeTable("isn't written while what the spec names is missing",
			func(agent hyperspikeiov1.RunnerAgent, want string) {
				r := create(agent)
				blocked, err := reconciler().syncAgentPolicy(ctx, r, forge(), "")
				Expect(err).NotTo(HaveOccurred())
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.reason).To(Equal(want))
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
					types.NamespacedName{Name: name + "-jobs", Namespace: DEFAULT}, &netv1.NetworkPolicy{}))).To(BeTrue())
			},
			Entry("a RuntimeClass", hyperspikeiov1.RunnerAgent{RuntimeClassName: gvisor}, reasonRuntimeClassNotFound),
			Entry("the gateway Service", hyperspikeiov1.RunnerAgent{
				Egress: hyperspikeiov1.RunnerAgentEgress{ModelGateway: gatewayRef}}, reasonModelGatewayNotFound),
			Entry("a gateway in the Runner's namespace", hyperspikeiov1.RunnerAgent{
				Egress: hyperspikeiov1.RunnerAgentEgress{ModelGateway: &hyperspikeiov1.ServicePortRef{Name: "gw", Port: 80}}},
				reasonModelGatewayInRunnerNamespace),
		)

		It("refuses a gateway port the Service doesn't have", func() {
			Expect(k8sClient.Create(ctx, gateway.DeepCopy())).To(Succeed())
			ref := *gatewayRef
			ref.Port = 9999
			r := create(hyperspikeiov1.RunnerAgent{Egress: hyperspikeiov1.RunnerAgentEgress{ModelGateway: &ref}})
			blocked, err := reconciler().syncAgentPolicy(ctx, r, forge(), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).NotTo(BeNil())
			Expect(blocked.message).To(ContainSubstring("no port 9999"))
		})

		It("is written, owned by the Runner, once everything exists, and removed with agent", func() {
			Expect(k8sClient.Create(ctx, gateway.DeepCopy())).To(Succeed())
			Expect(k8sClient.Create(ctx, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: gvisor}, Handler: "runsc"})).To(Succeed())
			r := create(hyperspikeiov1.RunnerAgent{RuntimeClassName: gvisor,
				Egress: hyperspikeiov1.RunnerAgentEgress{ModelGateway: gatewayRef}})
			blocked, err := reconciler().syncAgentPolicy(ctx, r, forge(), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).To(BeNil())

			np := &netv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-jobs", Namespace: DEFAULT}, np)).To(Succeed())
			Expect(metav1.IsControlledBy(np, r)).To(BeTrue())
			Expect(np.Spec.PolicyTypes).To(ConsistOf(netv1.PolicyTypeEgress))
			Expect(np.Spec.PodSelector.MatchLabels).To(Equal(map[string]string{runnerNameLabel: name, runnerJobLabel: labelTrue}))
			Expect(np.Spec.Egress).To(HaveLen(4))

			r.Spec.Agent = nil
			_, err = reconciler().syncAgentPolicy(ctx, r, forge(), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Name: name + "-jobs", Namespace: DEFAULT}, &netv1.NetworkPolicy{}))).To(BeTrue())
		})

		It("holds a remote Runner, which needs Cilium, before writing its config or pods", func() {
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-token", Namespace: DEFAULT},
				Data:       map[string][]byte{runnerTokenKey: []byte("t")},
			})).To(Succeed())
			DeferCleanup(cleanup, ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-token", Namespace: DEFAULT}})
			spec := agentSpec(hyperspikeiov1.RunnerAgent{})
			spec.Org = nil
			spec.Remote = &hyperspikeiov1.RunnerRemote{URL: "https://" + forgeHost,
				RegistrationTokenSecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: name + "-token"}, Key: runnerTokenKey}}
			Expect(k8sClient.Create(ctx, runner(spec))).To(Succeed())

			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := &hyperspikeiov1.Runner{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			ready := meta.FindStatusCondition(got.Status.Conditions, conditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(reasonCiliumRequired))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Name: runnerConfigName(got), Namespace: DEFAULT}, &corev1.ConfigMap{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.StatefulSet{}))).To(BeTrue())
		})

		It("scales a held Runner's StatefulSet to zero", func() {
			r := create(hyperspikeiov1.RunnerAgent{RuntimeClassName: gvisor})
			sts := runnerStatefulSet(r, testTarget("https://git.example"))
			sts.Spec.Replicas = new(int32(2))
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			DeferCleanup(cleanup, ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
			// Created without an owner, so it isn't the Runner's to scale.
			Expect(reconciler().holdAgentRunner(ctx, r)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(*sts.Spec.Replicas).To(BeEquivalentTo(2))

			sts.OwnerReferences = nil
			Expect(controllerutil.SetControllerReference(r, sts, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			Expect(reconciler().markAgentBlocked(ctx, r, &agentBlocked{reasonRuntimeClassNotFound, "no gvisor"})).To(Succeed())
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(*sts.Spec.Replicas).To(BeZero())
			Expect(meta.FindStatusCondition(r.Status.Conditions, conditionReady)).To(HaveField("Reason", reasonRuntimeClassNotFound))
		})
	})
})
