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
	"net/http"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// forgeError is the body of a forge's error response.
func forgeError(message string) map[string]string {
	const key = "message"
	return map[string]string{key: message}
}

var _ = Describe("A connection's token for what only a site admin may manage", func() {
	ctx := context.Background()
	const (
		tokenSecret = "org-owner-token"
		getVersion  = "GET /api/v1/version"
		adminOrgs   = "GET /api/v1/admin/orgs"
	)
	key := types.NamespacedName{Name: "preflight", Namespace: DEFAULT}
	version := fakeResponse{http.StatusOK, map[string]string{"version": "1.25.0"}}
	notAdmin := fakeResponse{http.StatusForbidden, forgeError("reqSiteAdmin")}
	scopeRefused := fakeResponse{http.StatusForbidden, forgeError("token does not have at least one of required scope(s): [read:admin]")}

	conn := func(f *fakeGitea) hyperspikeiov1.InstanceType {
		return hyperspikeiov1.InstanceType{Connection: &hyperspikeiov1.GiteaConnection{
			URL: f.URL,
			TokenSecretRef: corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: tokenSecret}, Key: runnerTokenKey},
		}}
	}
	readyOf := func(conds []metav1.Condition) *metav1.Condition {
		GinkgoHelper()
		c := meta.FindStatusCondition(conds, conditionReady)
		Expect(c).NotTo(BeNil())
		return c
	}

	BeforeEach(func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tokenSecret, Namespace: DEFAULT},
			Data:       map[string][]byte{runnerTokenKey: []byte("org-owner")},
		})).To(Succeed())
	})
	AfterEach(func() {
		cleanup(ctx, &hyperspikeiov1.User{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		cleanup(ctx, &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		for _, name := range []string{tokenSecret, key.Name + "-password"} {
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		}
	})

	Context("on a User", func() {
		userReconciler := func() *UserReconciler {
			return &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		}
		newUser := func(f *fakeGitea) {
			Expect(k8sClient.Create(ctx, &hyperspikeiov1.User{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec:       hyperspikeiov1.UserSpec{Email: "preflight@example.com", Instance: conn(f)},
			})).To(Succeed())
		}

		DescribeTable("is refused before anything is sent, and the User is released when deleted",
			func(me fakeResponse, message string) {
				f := newFakeGitea(map[string]fakeResponse{getVersion: version, adminOrgs: me})
				defer f.Close()
				newUser(f)
				r := userReconciler()

				res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.RequeueAfter).To(Equal(missingCapabilityRecheck),
					"the token's account being made an admin isn't watched")
				user := &hyperspikeiov1.User{}
				Expect(k8sClient.Get(ctx, key, user)).To(Succeed())
				cond := readyOf(user.Status.Conditions)
				Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				Expect(cond.Reason).To(Equal(reasonAdminTokenRequired))
				Expect(cond.Message).To(ContainSubstring(message))
				Expect(user.Status.Provisioned).To(BeFalse())
				Expect(f.writes()).To(BeEmpty())

				Expect(k8sClient.Delete(ctx, user)).To(Succeed())
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, user))).To(BeTrue(),
					"an account never created holds no finalizer")
				Expect(f.writes()).To(BeEmpty())
			},
			Entry("an org owner's token", notAdmin, "reqSiteAdmin"),
			Entry("a site admin's token without the admin scope", scopeRefused, "read:admin"),
		)

		It("is kept when the account was created, and the token later changed", func() {
			f := newFakeGitea(map[string]fakeResponse{getVersion: version, adminOrgs: notAdmin})
			defer f.Close()
			newUser(f)
			r := userReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			user := &hyperspikeiov1.User{}
			Expect(k8sClient.Get(ctx, key, user)).To(Succeed())
			user.Status.Provisioned = true
			Expect(k8sClient.Status().Update(ctx, user)).To(Succeed())

			Expect(k8sClient.Delete(ctx, user)).To(Succeed())
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(missingCapabilityRecheck))
			Expect(k8sClient.Get(ctx, key, user)).To(Succeed())
			Expect(user.Finalizers).To(ContainElement(userFinalizer),
				"the account may still be in the forge")
			Expect(readyOf(user.Status.Conditions).Reason).To(Equal(reasonAdminTokenRequired))
			Expect(f.writes()).To(BeEmpty())
		})
	})

	It("refuses an instance-wide Runner on an org owner's token", func() {
		f := newFakeGitea(map[string]fakeResponse{getVersion: version, adminOrgs: notAdmin})
		defer f.Close()
		instance := conn(f)
		Expect(k8sClient.Create(ctx, &hyperspikeiov1.Runner{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       hyperspikeiov1.RunnerSpec{Instance: &instance},
		})).To(Succeed())
		r := &RunnerReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(missingCapabilityRecheck))
		runner := &hyperspikeiov1.Runner{}
		Expect(k8sClient.Get(ctx, key, runner)).To(Succeed())
		cond := readyOf(runner.Status.Conditions)
		Expect(cond.Reason).To(Equal(reasonAdminTokenRequired))
		Expect(cond.Message).To(ContainSubstring("an instance-wide Runner"))
		Expect(f.writes()).To(BeEmpty())
	})

	DescribeTable("requireSiteAdmin",
		func(me fakeResponse, want string) {
			f := newFakeGitea(map[string]fakeResponse{adminOrgs: me})
			defer f.Close()
			err := requireSiteAdmin(&hclient.Client{Client: f.client()}, "it")
			refused, isRefused := errors.AsType[*missingCapability](err)
			switch want {
			case "ok":
				Expect(err).NotTo(HaveOccurred())
			case "refused":
				Expect(isRefused).To(BeTrue())
				Expect(refused.reason).To(Equal(reasonAdminTokenRequired))
			default:
				Expect(err).To(HaveOccurred())
				Expect(isRefused).To(BeFalse(), "a failure to ask is retried, not reported as the token's")
			}
		},
		Entry("a site admin's token", fakeResponse{http.StatusOK, []g.Organization{}}, "ok"),
		Entry("an org owner's token", notAdmin, "refused"),
		Entry("a token without the admin scope", scopeRefused, "refused"),
		Entry("a token the forge doesn't know", fakeResponse{http.StatusUnauthorized, forgeError("invalid token")},
			"error"),
		Entry("a forge that can't answer", fakeResponse{http.StatusBadGateway, forgeError("bad gateway")},
			"error"),
	)
})
