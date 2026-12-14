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

var _ = Describe("Trusting the certificate's issuer", func() {
	ctx := context.Background()
	const name = "trust-test"
	key := types.NamespacedName{Name: name, Namespace: DEFAULT}
	envOf := func(c *corev1.Container) map[string]string {
		out := map[string]string{}
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}
	volumeNamed := func(pod corev1.PodSpec, name string) *corev1.Volume {
		for i := range pod.Volumes {
			if pod.Volumes[i].Name == name {
				return &pod.Volumes[i]
			}
		}
		return nil
	}

	It("does nothing unless asked, or without tls", func() {
		for _, spec := range []hyperspikeiov1.ForgeSpec{{TLS: true}, {TrustCertIssuer: true}} {
			pod := corev1.PodSpec{Containers: []corev1.Container{{Name: Gitea}}}
			applyIssuerTrust(&hyperspikeiov1.Forge{Spec: spec}, &pod)
			Expect(pod.Volumes).To(BeEmpty())
			Expect(pod.Containers[0].Env).To(BeEmpty())
		}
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
					TLS:             true,
					TrustCertIssuer: true,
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

		It("mounts only ca.crt on the forge, adds it to SSL_CERT_DIR, and comes off again", func() {
			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			sts := live()
			pod := sts.Spec.Template.Spec

			v := volumeNamed(pod, issuerCAVolume)
			Expect(v).NotTo(BeNil())
			Expect(v.Secret.SecretName).To(Equal(name + "-tls"))
			Expect(v.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}),
				"the forge's own certificate and key must not be trusted as roots")
			Expect(*v.Secret.Optional).To(BeTrue(), "an issuer without ca.crt must not keep the pod from starting")

			forge := containerNamed(pod.Containers, Gitea)
			Expect(forge.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: issuerCAVolume, MountPath: issuerCADir, ReadOnly: true}))
			Expect(envOf(forge)).To(HaveKeyWithValue("SSL_CERT_DIR", "/etc/ssl/certs:"+issuerCADir))
			for _, c := range []string{anvilContainer, "shipper"} {
				Expect(envOf(containerNamed(pod.Containers, c))).NotTo(HaveKey("SSL_CERT_DIR"), c)
			}

			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			Expect(live().ResourceVersion).To(Equal(sts.ResourceVersion), "a second reconcile should not roll the pod")

			gitea.Spec.TrustCertIssuer = false
			Expect(r.upsertGiteaSts(ctx, gitea, "", nil)).To(Succeed())
			pod = live().Spec.Template.Spec
			Expect(volumeNamed(pod, issuerCAVolume)).To(BeNil())
			Expect(envOf(containerNamed(pod.Containers, Gitea))).NotTo(HaveKey("SSL_CERT_DIR"))
		})
	})

	DescribeTable("validation",
		func(spec hyperspikeiov1.ForgeSpec, want string) {
			g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "trust-cel", Namespace: DEFAULT}, Spec: spec}
			err := k8sClient.Create(ctx, g)
			if want == "" {
				Expect(err).NotTo(HaveOccurred())
				cleanup(ctx, g)
				return
			}
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("with tls", hyperspikeiov1.ForgeSpec{TLS: true, TrustCertIssuer: true}, ""),
		Entry("without tls", hyperspikeiov1.ForgeSpec{TrustCertIssuer: true}, "trustCertIssuer needs tls"),
	)
})
