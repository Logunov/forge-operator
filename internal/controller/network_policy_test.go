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
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

// forgesNamespace is a Forge namespace other than the test default.
const forgesNamespace = "forges"

var _ = Describe("NetworkPolicies", func() {
	ctx := context.Background()
	const opNS = "forge-operator-system"

	instance := func() *hyperspikeiov1.Forge {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "np", Namespace: DEFAULT}}
		g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		return g
	}
	nsPeer := func(name string) netv1.NetworkPolicyPeer { return namespacePeer(name) }
	// clients are the namespaces of the instance's Runners and Woodpeckers.
	runnerNS := []string{"ci", "team-a"}
	clients := forgeClients{runners: runnerNS, woodpeckers: []string{"wp"}}
	forgePeer := func(role string, namespaces ...string) netv1.NetworkPolicyPeer {
		return netv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: namespaceNameLabel, Operator: metav1.LabelSelectorOpIn, Values: namespaces,
			}}},
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
				roleLabel: role, instanceLabel: "np", instanceNamespaceLabel: DEFAULT,
			}},
		}
	}
	ruleFor := func(p *netv1.NetworkPolicy, port string) []netv1.NetworkPolicyIngressRule {
		var out []netv1.NetworkPolicyIngressRule
		for _, r := range p.Spec.Ingress {
			for _, pp := range r.Ports {
				if pp.Port.String() == port {
					out = append(out, r)
				}
			}
		}
		return out
	}

	It("creates nothing when disabled", func() {
		g := instance()
		g.Spec.NetworkPolicy.Enabled = false
		Expect(desiredNetworkPolicies(g, opNS, clients)).To(BeEmpty())
		g.Spec.NetworkPolicy = nil
		Expect(desiredNetworkPolicies(g, opNS, clients)).To(BeEmpty())
	})

	It("admits the ingress controller, runners and the operator to Gitea's HTTP port", func() {
		p := desiredNetworkPolicies(instance(), opNS, clients)["np"]
		Expect(p.Spec.PolicyTypes).To(Equal([]netv1.PolicyType{netv1.PolicyTypeIngress}), "egress stays open")
		Expect(p.Spec.PodSelector.MatchExpressions).To(ContainElement(HaveField("Key", roleLabel)), "runner pods excluded")

		http := ruleFor(p, "http")
		Expect(http).To(HaveLen(1))
		Expect(http[0].From).To(ContainElements(nsPeer(nginxNamespace), nsPeer(opNS)))
		runners := forgePeer(roleRunner, runnerNS...)
		Expect(http[0].From).To(ContainElement(runners), "this Forge's runners, in its Runners' namespaces")
		Expect(http[0].From).To(ContainElement(forgePeer(roleWoodpecker, "wp")), "this Forge's Woodpeckers, in theirs")

		ssh := ruleFor(p, "ssh")
		Expect(ssh).To(HaveLen(1))
		Expect(ssh[0].From).To(Equal([]netv1.NetworkPolicyPeer{runners}), "only runners by default")
	})

	It("admits no runners or Woodpeckers, and nothing to SSH, when none works for the instance", func() {
		all := desiredNetworkPolicies(instance(), opNS, forgeClients{})
		p := all["np"]
		Expect(ruleFor(p, "http")[0].From).To(Equal([]netv1.NetworkPolicyPeer{nsPeer(nginxNamespace), nsPeer(opNS)}))
		Expect(all["np-db"].Spec.Ingress[0].From).To(HaveLen(3), "Gitea, the cluster's pods and its operator only")
		Expect(ruleFor(p, "ssh")).To(BeEmpty(), "a rule with no peers would admit everyone")
	})

	It("opens SSH to everyone with externalSSH", func() {
		g := instance()
		g.Spec.ExternalSSH = true
		ssh := ruleFor(desiredNetworkPolicies(g, opNS, clients)["np"], "ssh")
		Expect(ssh).To(HaveLen(1))
		Expect(ssh[0].From).To(BeEmpty())
	})

	It("defaults the ingress controller by class, and uses ingressFrom and clientsFrom", func() {
		g := instance()
		g.Spec.Ingress.ClassName = openShiftIngressClass
		peers, ok := ingressPeers(g)
		Expect(ok).To(BeTrue())
		Expect(peers[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue(openShiftIngressLabel, "ingress"))

		g.Spec.Ingress.ClassName = "traefik"
		_, ok = ingressPeers(g)
		Expect(ok).To(BeFalse())

		g.Spec.NetworkPolicy.IngressFrom = []netv1.NetworkPolicyPeer{nsPeer("traefik")}
		g.Spec.NetworkPolicy.ClientsFrom = []netv1.NetworkPolicyPeer{nsPeer("woodpecker")}
		p := desiredNetworkPolicies(g, opNS, clients)["np"]
		Expect(ruleFor(p, "http")[0].From).To(ContainElements(nsPeer("traefik"), nsPeer("woodpecker")))
		Expect(ruleFor(p, "ssh")[0].From).To(ContainElement(nsPeer("woodpecker")))
	})

	It("admits Gitea, the cluster's own pods and its operator to the database", func() {
		p := desiredNetworkPolicies(instance(), opNS, clients)["np-db"]
		Expect(p.Spec.PodSelector.MatchLabels).To(Equal(map[string]string{"cluster-name": "np-np", "application": "spilo"}))
		from := p.Spec.Ingress[0].From
		Expect(p.Spec.Ingress[0].Ports).To(BeEmpty(), "all ports, for replication and the operator")
		Expect(from).To(ContainElement(nsPeer(zalandoOperatorNamespace)))
		Expect(from).To(ContainElement(HaveField("PodSelector.MatchLabels", HaveKeyWithValue("cluster-name", "np-np"))))
		Expect(from).To(ContainElement(HaveField("PodSelector.MatchLabels", HaveKeyWithValue("app.kubernetes.io/instance", "np"))))
		Expect(from).To(ContainElement(forgePeer(roleWoodpecker, "wp")), "Woodpecker keeps its database on the cluster")

		g := instance()
		g.Spec.Postgres.Provider = "cnpg"
		cnpg := desiredNetworkPolicies(g, opNS, clients)["np-db"]
		Expect(cnpg.Spec.PodSelector.MatchLabels).To(Equal(map[string]string{"cnpg.io/cluster": "np-db"}))
		Expect(cnpg.Spec.Ingress[0].From).To(ContainElement(nsPeer(cnpgOperatorNamespace)))
	})

	It("covers Valkey only when enabled, and metrics only with prometheus", func() {
		g := instance()
		Expect(desiredNetworkPolicies(g, opNS, clients)).NotTo(HaveKey("np-valkey"))
		g.Spec.Valkey = true
		g.Spec.Prometheus = true
		g.Spec.NetworkPolicy.OperatorsFrom = []netv1.NetworkPolicyPeer{nsPeer("operators")}
		all := desiredNetworkPolicies(g, opNS, clients)
		Expect(all).To(HaveKey("np-valkey"))
		Expect(all["np-valkey"].Spec.Ingress[0].From).To(ContainElement(nsPeer("operators")))
		Expect(all["np-valkey"].Spec.Ingress[0].From).NotTo(ContainElement(nsPeer(valkeyOperatorNamespace)))
		Expect(ruleFor(all["np-valkey"], "9121")).To(HaveLen(1))
		Expect(ruleFor(all["np-db"], "9187")).To(HaveLen(1))
		Expect(ruleFor(all["np"], "http")).To(HaveLen(2), "ingress rule and metrics rule")
		Expect(ruleFor(all["np"], anvilMetricsPortName)).To(HaveLen(1), "anvil's metrics")
		Expect(ruleFor(desiredNetworkPolicies(instance(), opNS, clients)["np"], anvilMetricsPortName)).To(BeEmpty())
	})

	It("labels runner pods with their role and Forge, outside the immutable selector", func() {
		runner := &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: DEFAULT}, Spec: hyperspikeiov1.RunnerSpec{Replicas: new(int32(1))}}
		t := testTarget("http://git")
		t.forge = types.NamespacedName{Name: "ci-forge", Namespace: forgesNamespace}
		sts := runnerStatefulSet(runner, t)
		Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(roleLabel, roleRunner))
		Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(instanceLabel, "ci-forge"))
		Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(instanceNamespaceLabel, forgesNamespace))
		for _, k := range []string{roleLabel, instanceLabel, instanceNamespaceLabel} {
			Expect(sts.Spec.Selector.MatchLabels).NotTo(HaveKey(k))
		}

		// spec.remote's forge isn't one the operator deploys.
		Expect(runnerStatefulSet(runner, testTarget("http://git")).Spec.Template.Labels).NotTo(HaveKey(instanceLabel))
	})

	It("finds the namespaces of the Runners that register with a Forge, directly or through an Org", func() {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "np-runners", Namespace: DEFAULT}}
		org := &hyperspikeiov1.Org{ObjectMeta: metav1.ObjectMeta{Name: "np-runners-org", Namespace: DEFAULT},
			Spec: hyperspikeiov1.OrgSpec{Instance: hyperspikeiov1.InstanceType{Name: g.Name}}}
		Expect(k8sClient.Create(ctx, org)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, org) })
		mk := func(name string, spec hyperspikeiov1.RunnerSpec) *hyperspikeiov1.Runner {
			return &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}, Spec: spec}
		}
		direct := mk("np-runners-direct", hyperspikeiov1.RunnerSpec{Instance: &hyperspikeiov1.InstanceType{Name: g.Name}})
		viaOrg := mk("np-runners-org", hyperspikeiov1.RunnerSpec{Org: &hyperspikeiov1.OrgRef{Name: org.Name}})
		elsewhere := types.NamespacedName{Name: "elsewhere", Namespace: DEFAULT}
		other := mk("np-runners-other", hyperspikeiov1.RunnerSpec{Instance: &hyperspikeiov1.InstanceType{Name: elsewhere.Name}})

		namespaces := func() forgeClients {
			GinkgoHelper()
			c, err := forgeClientNamespaces(ctx, k8sClient, g)
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		runners := forgeClientHandler(k8sClient, runnerForge)
		Expect(namespaces().runners).To(BeEmpty())
		Expect(created(runners, other)).To(Equal([]reconcile.Request{{
			NamespacedName: elsewhere}}))
		for _, rn := range []*hyperspikeiov1.Runner{direct, viaOrg} {
			Expect(created(runners, rn)).To(Equal([]reconcile.Request{{
				NamespacedName: client.ObjectKeyFromObject(g)}}))
		}
		// Moving to another Forge reconciles both.
		Expect(updated(runners, other, direct)).To(ConsistOf(
			reconcile.Request{NamespacedName: elsewhere},
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(g)}))
		Expect(k8sClient.Create(ctx, viaOrg)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, viaOrg) })
		Expect(namespaces().runners).To(Equal([]string{DEFAULT}))

		wp := &hyperspikeiov1.Woodpecker{ObjectMeta: metav1.ObjectMeta{Name: "np-runners-wp", Namespace: DEFAULT},
			Spec: hyperspikeiov1.WoodpeckerSpec{Org: &hyperspikeiov1.OrgRef{Name: org.Name}}}
		woodpeckers := forgeClientHandler(k8sClient, woodpeckerForgeKey)
		Expect(created(woodpeckers, wp)).To(Equal([]reconcile.Request{{
			NamespacedName: client.ObjectKeyFromObject(g)}}))
		// A connection, or an instance with no name, isn't a Forge.
		for _, inst := range []hyperspikeiov1.InstanceType{{}, {Connection: &hyperspikeiov1.GiteaConnection{}}} {
			wp.Spec.Instance = &inst
			Expect(created(woodpeckers, wp)).To(BeEmpty())
		}

		// Pointing the Org at another Forge, or deleting it, reconciles
		// the Forge it worked in, which then drops its Runners.
		orgs := forgeClientHandler(k8sClient, orgForgeKey)
		moved := org.DeepCopy()
		moved.Spec.Instance.Name = elsewhere.Name
		Expect(updated(orgs, org, moved)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(g)},
			reconcile.Request{NamespacedName: elsewhere}))
		Expect(deleted(orgs, org)).To(Equal([]reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(g)}}))
		Expect(k8sClient.Delete(ctx, org)).To(Succeed())
		Eventually(func() []string { return namespaces().runners }).Should(BeEmpty())
	})

	It("admits any runner or Woodpecker with clientScope Cluster", func() {
		g := instance()
		g.Spec.NetworkPolicy.ClientScope = hyperspikeiov1.ClientScopeCluster
		all := desiredNetworkPolicies(g, opNS, forgeClients{})
		anyPeer := func(role string) netv1.NetworkPolicyPeer {
			return netv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{roleLabel: role}},
			}
		}
		Expect(ruleFor(all["np"], "http")[0].From).To(ContainElements(anyPeer(roleRunner), anyPeer(roleWoodpecker)))
		Expect(ruleFor(all["np"], "ssh")[0].From).To(ContainElement(anyPeer(roleRunner)))
		Expect(all["np-db"].Spec.Ingress[0].From).To(ContainElement(anyPeer(roleWoodpecker)))
	})

	It("resolves an unset clientScope to Forge for a new Forge and Cluster for one that predates it", func() {
		rec := events.NewFakeRecorder(5)
		r := &ForgeReconciler{Recorder: rec}

		fresh := instance()
		r.resolveClientScope(fresh)
		Expect(fresh.Status.ClientScope).To(Equal(hyperspikeiov1.ClientScopeForge))
		Expect(clusterClientScope(fresh)).To(BeFalse())
		Expect(rec.Events).To(BeEmpty())

		old := instance()
		old.Status.Image = "gitea/gitea:1.26.2"
		r.resolveClientScope(old)
		Expect(old.Status.ClientScope).To(Equal(hyperspikeiov1.ClientScopeCluster))
		Expect(clusterClientScope(old)).To(BeTrue())
		Expect(rec.Events).To(Receive(ContainSubstring("NetworkPolicyClientScope")))

		// Recorded once: a later reconcile keeps it, without another event.
		r.resolveClientScope(old)
		Expect(old.Status.ClientScope).To(Equal(hyperspikeiov1.ClientScopeCluster))
		Expect(rec.Events).To(BeEmpty())

		// The spec wins over what was recorded.
		old.Spec.NetworkPolicy.ClientScope = hyperspikeiov1.ClientScopeForge
		Expect(clusterClientScope(old)).To(BeFalse())
		fresh.Spec.NetworkPolicy.ClientScope = hyperspikeiov1.ClientScopeCluster
		Expect(clusterClientScope(fresh)).To(BeTrue())
	})

	It("reconciles every Forge when a client's Forge can't be read", func() {
		newGitea(ctx, "np-fallback")
		g := &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "np-fallback", Namespace: DEFAULT}, g)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, g) })
		failing := forgeClientHandler(k8sClient, func(context.Context, client.Client, *hyperspikeiov1.Runner) (types.NamespacedName, bool, error) {
			return types.NamespacedName{}, false, errors.New("cache unavailable")
		})
		rn := &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "np-fallback", Namespace: DEFAULT}}
		Expect(created(failing, rn)).To(ContainElement(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(g)}))
	})

	It("creates, updates and deletes the policies", func() {
		const name = "np-reconcile"
		newGitea(ctx, name)
		g := &hyperspikeiov1.Forge{}
		key := types.NamespacedName{Name: name, Namespace: DEFAULT}
		Expect(k8sClient.Get(ctx, key, g)).To(Succeed())
		DeferCleanup(func() {
			for _, n := range networkPolicyNames(g) {
				cleanup(ctx, &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: DEFAULT}})
			}
			cleanup(ctx, g)
		})
		r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20), OperatorNamespace: opNS}

		g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		Expect(r.upsertNetworkPolicies(ctx, g)).To(Succeed())
		p := &netv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, key, p)).To(Succeed())
		Expect(metav1.IsControlledBy(p, g)).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, &netv1.NetworkPolicy{})).To(Succeed())

		g.Spec.ExternalSSH = true
		Expect(r.upsertNetworkPolicies(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, p)).To(Succeed())
		Expect(ruleFor(p, "ssh")[0].From).To(BeEmpty())

		rv := p.ResourceVersion
		Expect(r.upsertNetworkPolicies(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, p)).To(Succeed())
		Expect(p.ResourceVersion).To(Equal(rv), "no write when unchanged")

		g.Spec.NetworkPolicy.Enabled = false
		Expect(r.upsertNetworkPolicies(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, &netv1.NetworkPolicy{})).NotTo(Succeed())
	})
})

// handled runs fn against h with a fresh queue and returns what it enqueued.
func handled(fn func(workqueue.TypedRateLimitingInterface[reconcile.Request])) []reconcile.Request {
	GinkgoHelper()
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	fn(q)
	var out []reconcile.Request
	for q.Len() > 0 {
		r, _ := q.Get()
		out = append(out, r)
		q.Done(r)
	}
	return out
}

func created(h handler.EventHandler, obj client.Object) []reconcile.Request {
	return handled(func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		h.Create(context.Background(), event.CreateEvent{Object: obj}, q)
	})
}

func updated(h handler.EventHandler, old, obj client.Object) []reconcile.Request {
	return handled(func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		h.Update(context.Background(), event.UpdateEvent{ObjectOld: old, ObjectNew: obj}, q)
	})
}

func deleted(h handler.EventHandler, obj client.Object) []reconcile.Request {
	return handled(func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		h.Delete(context.Background(), event.DeleteEvent{Object: obj}, q)
	})
}
