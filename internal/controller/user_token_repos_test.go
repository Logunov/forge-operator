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
	"net/http"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// writeRepository is the scope that lets a token push.
const (
	writeRepository = "write:repository"
	readRepository  = "read:repository"
)

// botToken is the name of a bot's token in the tests.
const botToken = "agent"

var _ = Describe("User tokens limited to repositories", func() {
	ctx := context.Background()
	const (
		name      = "repo-bot"
		adminToks = "/api/v1/admin/users/" + name + "/tokens"
		userToks  = "/api/v1/users/" + name + "/tokens"
		limited   = "limited"
		open      = "open"
		apiRepo   = "platform/api"
	)
	secretKey := func(token string) types.NamespacedName {
		return types.NamespacedName{Name: name + "-" + token + "-token", Namespace: DEFAULT}
	}
	scopes := []string{writeRepository, "write:issue"}

	bot := func(tokens ...hyperspikeiov1.AccessToken) *hyperspikeiov1.User {
		return &hyperspikeiov1.User{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperspikeiov1.UserSpec{
				Bot:      true,
				Email:    name + "@noreply.example.com",
				Instance: hyperspikeiov1.InstanceType{Name: "bot-forge"},
				Tokens:   tokens,
			},
		}
	}
	syncFor := func(f *fakeGitea, info forgeInfo) *userSync {
		return &userSync{
			UserReconciler: &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()},
			h: &hclient.Client{Client: f.client(),
				Instance: &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "repo-forge", Namespace: DEFAULT}}},
			api:   f.caller(),
			basic: func(string, string) forgeCaller { return f.caller() },
			forge: &info,
		}
	}

	BeforeEach(func() {
		admin := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "repo-forge-admin", Namespace: DEFAULT},
			Data:       map[string][]byte{USERNAME: []byte("gitea"), PASSWORD: []byte("admin-pw")},
		}
		Expect(k8sClient.Create(ctx, admin)).To(Succeed())
		DeferCleanup(cleanup, ctx, admin)
	})

	// envtest has no garbage collector to delete the User's Secrets.
	AfterEach(func() {
		for _, t := range []string{limited, open} {
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretKey(t).Name, Namespace: DEFAULT}})
		}
	})

	DescribeTable("refuses scopes Forgejo doesn't allow on a limited token",
		func(scope string, ok bool) {
			u := bot(hyperspikeiov1.AccessToken{Name: limited, Scopes: []string{scope}, Repositories: []string{apiRepo}})
			err := k8sClient.Create(ctx, u)
			if ok {
				Expect(err).NotTo(HaveOccurred())
				cleanup(ctx, u)
				return
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "want Invalid, got %v", err)
			Expect(err).To(MatchError(ContainSubstring("can only have issue and repository scopes")))
		},
		Entry(writeRepository, writeRepository, true),
		Entry("read:issue", "read:issue", true),
		Entry("write:package", "write:package", false),
		Entry("all", "all", false),
	)

	It("refuses a repository that isn't owner/name", func() {
		u := bot(hyperspikeiov1.AccessToken{Name: limited, Scopes: scopes, Repositories: []string{"api"}})
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, u))).To(BeTrue())
	})

	It("limits the token on Forgejo and replaces it when the list changes", func() {
		u := bot(hyperspikeiov1.AccessToken{Name: limited, Scopes: scopes, Repositories: []string{apiRepo}})
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(cleanup, ctx, u)

		f := newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:  {http.StatusOK, []*g.AccessToken{}},
			"POST " + adminToks: {http.StatusCreated, g.AccessToken{ID: 7, Name: limited, Token: "minted"}},
		})
		defer f.Close()
		Expect(syncFor(f, newForgeInfo("17.0.2+gitea-1.22.0")).syncTokens(ctx, u)).To(Succeed())
		w := f.writes()
		Expect(w).To(HaveLen(1))
		limit, err := json.Marshal(w[0].body["repositories"])
		Expect(err).NotTo(HaveOccurred())
		Expect(limit).To(MatchJSON(`[{"owner": "platform", "name": "api"}]`))

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey(limited), secret)).To(Succeed())
		Expect(secret.Annotations).To(HaveKeyWithValue(tokenRepositoriesAnnotation, apiRepo))
		Expect(u.Status.Tokens).To(ConsistOf(HaveField("Repositories", []string{apiRepo})))

		// The same list leaves the token alone.
		f2 := newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks: {http.StatusOK, []*g.AccessToken{{ID: 7, Name: limited}}},
		})
		defer f2.Close()
		Expect(syncFor(f2, newForgeInfo("17.0.2+gitea-1.22.0")).syncTokens(ctx, u)).To(Succeed())
		Expect(f2.writes()).To(BeEmpty())

		// A new list replaces it.
		u.Spec.Tokens[0].Repositories = []string{apiRepo, "platform/web"}
		f3 := newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:           {http.StatusOK, []*g.AccessToken{{ID: 7, Name: limited}}},
			"DELETE " + adminToks + "/7": {http.StatusNoContent, nil},
			"POST " + adminToks:          {http.StatusCreated, g.AccessToken{ID: 8, Name: limited, Token: "again"}},
		})
		defer f3.Close()
		Expect(syncFor(f3, newForgeInfo("17.0.2+gitea-1.22.0")).syncTokens(ctx, u)).To(Succeed())
		Expect(f3.writes()).To(HaveLen(2))
		Expect(k8sClient.Get(ctx, secretKey(limited), secret)).To(Succeed())
		Expect(secret.Annotations).To(HaveKeyWithValue(tokenRepositoriesAnnotation, apiRepo+",platform/web"))
	})

	It("doesn't create a limited token on Gitea, revokes one made before, and still syncs the others", func() {
		u := bot(
			hyperspikeiov1.AccessToken{Name: limited, Scopes: scopes, Repositories: []string{apiRepo}},
			hyperspikeiov1.AccessToken{Name: open, Scopes: scopes},
		)
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(cleanup, ctx, u)
		// The limited token existed, unlimited, before repositories were
		// added to it.
		held := &g.AccessToken{ID: 5, Name: limited, Token: "broad"}
		r := &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		Expect(r.writeTokenSecret(ctx, u, secretKey(limited).Name, held,
			&hyperspikeiov1.AccessToken{Name: limited, Scopes: scopes})).To(Succeed())
		u.Status.Tokens = []hyperspikeiov1.AccessTokenStatus{{Name: limited, ID: 5, SecretName: secretKey(limited).Name}}

		f := newFakeGitea(map[string]fakeResponse{
			"GET " + userToks:           {http.StatusOK, []*g.AccessToken{{ID: 5, Name: limited}}},
			"DELETE " + userToks + "/5": {http.StatusNoContent, nil},
			"POST " + userToks:          {http.StatusCreated, g.AccessToken{ID: 6, Name: open, Token: "minted"}},
		})
		defer f.Close()
		s := syncFor(f, newForgeInfo("1.27.3"))
		Expect(s.syncTokens(ctx, u)).To(Succeed())

		Expect(s.missing).To(HaveOccurred())
		Expect(s.missing.reason).To(Equal(reasonTokenRepositoriesUnsupported))
		Expect(s.missing.message).To(ContainSubstring(limited))
		routes := make([]string, 0, len(f.writes()))
		for _, w := range f.writes() {
			routes = append(routes, w.route)
		}
		Expect(routes).To(ConsistOf("DELETE "+userToks+"/5", "POST "+userToks))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey(limited), &corev1.Secret{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, secretKey(open), &corev1.Secret{})).To(Succeed())
		Expect(u.Status.Tokens).To(ConsistOf(HaveField("Name", open)))
	})
})
