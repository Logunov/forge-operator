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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("Egress proxy", func() {
	ctx := context.Background()
	const (
		name     = "proxy-test"
		squid    = "http://squid.corp:3128"
		wantNoPx = "localhost,127.0.0.1,::1,.svc,.example.internal,$(KUBERNETES_SERVICE_HOST),mirror,10.0.0.0/8"
	)
	key := types.NamespacedName{Name: name, Namespace: DEFAULT}
	proxy := func() *hyperspikeiov1.ProxySpec {
		return &hyperspikeiov1.ProxySpec{HTTP: squid, HTTPS: squid, NoProxy: []string{"mirror", ".svc", "10.0.0.0/8"}}
	}
	envOf := func(c *corev1.Container) map[string]string {
		out := map[string]string{}
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}

	It("sets each variable in both cases, with the cluster's hosts always direct", func() {
		gitea := &hyperspikeiov1.Forge{}
		Expect(proxyEnv(gitea, "example.internal")).To(BeNil())
		_, ok := proxyConfig(gitea)
		Expect(ok).To(BeFalse())

		gitea.Spec.Proxy = proxy()
		env := envOf(&corev1.Container{Env: proxyEnv(gitea, "example.internal")})
		Expect(env).To(Equal(map[string]string{
			"HTTP_PROXY": squid, "http_proxy": squid,
			"HTTPS_PROXY": squid, "https_proxy": squid,
			"NO_PROXY": wantNoPx, "no_proxy": wantNoPx,
		}), ".svc, which the operator adds, isn't listed twice")
		cfg, ok := proxyConfig(gitea)
		Expect(ok).To(BeTrue())
		Expect(cfg).To(Equal("PROXY_ENABLED=true"))

		gitea.Spec.Proxy = &hyperspikeiov1.ProxySpec{HTTPS: squid}
		env = envOf(&corev1.Container{Env: proxyEnv(gitea, "cluster.local")})
		Expect(env).NotTo(HaveKey("HTTP_PROXY"), "plain http goes direct")
		Expect(env).To(HaveKeyWithValue("HTTPS_PROXY", squid))
	})

	Describe("on the pod", func() {
		var (
			r     *ForgeReconciler
			gitea *hyperspikeiov1.Forge
		)
		live := func() *appsv1.StatefulSet {
			GinkgoHelper()
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			return sts
		}
		BeforeEach(func() {
			r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
			Expect(k8sClient.Create(ctx, &hyperspikeiov1.Forge{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
				Spec: hyperspikeiov1.ForgeSpec{
					ClusterDomain:   "example.internal",
					Proxy:           proxy(),
					ExtraContainers: []corev1.Container{{Name: "shipper", Image: "fluent-bit"}},
				},
			})).To(Succeed())
			gitea = &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
		})
		AfterEach(func() {
			cleanup(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
			cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		})

		It("goes on the forge and anvil, not the user's containers, and comes off again", func() {
			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			sts := live()
			pod := sts.Spec.Template.Spec
			for _, c := range []string{Gitea, anvilContainer} {
				env := envOf(containerNamed(pod.Containers, c))
				Expect(env).To(HaveKeyWithValue("HTTPS_PROXY", squid), c)
				Expect(env).To(HaveKeyWithValue("no_proxy", wantNoPx), c)
			}
			Expect(envOf(containerNamed(pod.Containers, "shipper"))).NotTo(HaveKey("HTTPS_PROXY"))

			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			Expect(live().ResourceVersion).To(Equal(sts.ResourceVersion), "a second reconcile should not roll the pod")

			gitea.Spec.Proxy = nil
			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			Expect(envOf(containerNamed(live().Spec.Template.Spec.Containers, Gitea))).NotTo(HaveKey("HTTPS_PROXY"))
		})
	})

	DescribeTable("validation",
		func(p *hyperspikeiov1.ProxySpec, want string) {
			g := &hyperspikeiov1.Forge{
				ObjectMeta: metav1.ObjectMeta{Name: "proxy-cel", Namespace: DEFAULT},
				Spec:       hyperspikeiov1.ForgeSpec{Proxy: p},
			}
			err := k8sClient.Create(ctx, g)
			if want == "" {
				Expect(err).NotTo(HaveOccurred())
				cleanup(ctx, g)
				return
			}
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("a proxy for both", proxy(), ""),
		Entry("neither URL", &hyperspikeiov1.ProxySpec{NoProxy: []string{"mirror"}}, "set http, https or both"),
		Entry("credentials in the URL", &hyperspikeiov1.ProxySpec{HTTP: "http://user:pass@squid.corp:3128"}, "spec.proxy.http"),
		Entry("a path", &hyperspikeiov1.ProxySpec{HTTPS: "http://squid.corp:3128/x"}, "spec.proxy.https"),
		Entry("a list in one noProxy entry", &hyperspikeiov1.ProxySpec{HTTP: squid, NoProxy: []string{"a,b"}}, "spec.proxy.noProxy[0]"),
	)
})
