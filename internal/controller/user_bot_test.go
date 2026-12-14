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
	"maps"
	"net/http"
	"strconv"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

var _ = Describe("User bots", func() {
	ctx := context.Background()
	const (
		name         = "agent-bot"
		getUser      = "GET /api/v1/users/" + name
		listKeys     = "GET /api/v1/users/" + name + "/keys"
		editUserPath = "/api/v1/admin/users/" + name
		editUser     = "PATCH " + editUserPath
		createUsr    = "POST /api/v1/admin/users"
		userTokens   = "/api/v1/users/" + name + "/tokens"
		adminToks    = "/api/v1/admin/users/" + name + "/tokens"
	)
	// emailField is the account's email in the forge's JSON.
	const emailField = "email"
	email := name + "@noreply.example.com"
	// account is the bot's account as the forge reports it, with fields.
	// accountID is the forge's ID for the bot's account.
	const accountID = 42
	account := func(fields map[string]any) map[string]any {
		acct := map[string]any{"id": accountID, "login": name, emailField: email, "active": true, "restricted": true}
		maps.Copy(acct, fields)
		return acct
	}

	bot := func() *hyperspikeiov1.User {
		return &hyperspikeiov1.User{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperspikeiov1.UserSpec{
				Bot:      true,
				Email:    email,
				Instance: hyperspikeiov1.InstanceType{Name: "bot-forge"},
			},
		}
	}
	// owned is a bot that created its account, accountID.
	owned := func() *hyperspikeiov1.User {
		u := bot()
		u.Annotations = map[string]string{botAccountAnnotation: strconv.Itoa(accountID)}
		return u
	}
	gitea127 := newForgeInfo("1.27.3")
	gitea28 := newForgeInfo("28.4.0")
	forgejo17 := newForgeInfo("17.0.2+gitea-1.22.0")
	forgejo18 := newForgeInfo("18.0.0+gitea-1.22.0")

	// syncFor returns a userSync against f, as if the forge were f. instance
	// is the Forge the client was built from, nil for a connection.
	syncFor := func(f *fakeGitea, info forgeInfo, instance *hyperspikeiov1.Forge) *userSync {
		return &userSync{
			UserReconciler: &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()},
			h:              &hclient.Client{Client: f.client(), Instance: instance},
			api:            f.caller(),
			basic:          func(string, string) forgeCaller { return f.caller() },
			forge:          &info,
		}
	}

	Describe("validation", func() {
		AfterEach(func() { cleanup(ctx, bot()) })

		It("accepts a bot, including the empty password a Go client sends", func() {
			Expect(k8sClient.Create(ctx, bot())).To(Succeed())
		})

		DescribeTable("refuses a bot that someone could sign in to or that is an admin",
			func(change func(*hyperspikeiov1.UserSpec)) {
				u := bot()
				change(&u.Spec)
				err := k8sClient.Create(ctx, u)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "want Invalid, got %v", err)
				Expect(err).To(MatchError(ContainSubstring("a bot has no password, login source or admin rights")))
			},
			Entry("password", func(s *hyperspikeiov1.UserSpec) {
				s.Password = corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "pw"}, Key: PASSWORD}
			}),
			Entry("sourceId", func(s *hyperspikeiov1.UserSpec) { s.SourceId = 2 }),
			Entry("loginName", func(s *hyperspikeiov1.UserSpec) { s.LoginName = "someone" }),
			Entry("admin", func(s *hyperspikeiov1.UserSpec) { s.Admin = true }),
		)

		It("refuses turning an account into a bot, or a bot into an account", func() {
			u := bot()
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			u.Spec.Bot = false
			Expect(k8sClient.Update(ctx, u)).To(MatchError(ContainSubstring("bot can't be changed on an existing User")))

			person := &hyperspikeiov1.User{
				ObjectMeta: metav1.ObjectMeta{Name: "not-a-bot", Namespace: DEFAULT},
				Spec:       hyperspikeiov1.UserSpec{Email: "p@example.com", Instance: hyperspikeiov1.InstanceType{Name: "x"}},
			}
			Expect(k8sClient.Create(ctx, person)).To(Succeed())
			DeferCleanup(cleanup, ctx, person)
			person.Spec.Bot = true
			Expect(k8sClient.Update(ctx, person)).To(MatchError(ContainSubstring("bot can't be changed on an existing User")))
		})
	})

	Describe("the account", func() {
		It("creates a restricted account with a password nobody keeps", func() {
			f := newFakeGitea(map[string]fakeResponse{
				getUser:   {http.StatusNotFound, nil},
				createUsr: {http.StatusCreated, g.User{ID: accountID, UserName: name, Email: email, IsActive: true}},
				editUser:  {http.StatusOK, g.User{UserName: name, Email: email, IsActive: true, Restricted: true}},
				listKeys:  {http.StatusOK, []*g.PublicKey{}},
			})
			defer f.Close()

			u := bot()
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			DeferCleanup(cleanup, ctx, u)
			Expect(syncFor(f, gitea127, nil).upsertUser(ctx, u)).To(Succeed())
			// The account is recorded as the bot's own.
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(u), u)).To(Succeed())
			Expect(u.Annotations).To(HaveKeyWithValue(botAccountAnnotation, strconv.Itoa(accountID)))
			w := f.writes()
			Expect(w).To(HaveLen(2))
			Expect(w[0].route).To(Equal(createUsr))
			Expect(w[0].body).To(HaveKeyWithValue("password", HaveLen(botPasswordLength)))
			Expect(w[1].route).To(Equal(editUser))
			Expect(w[1].body).To(HaveKeyWithValue("restricted", true))
			// Gitea 1.27 has no bot type to set.
			Expect(w[1].body).NotTo(HaveKey("type"))

			// No password Secret is written.
			err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-password", Namespace: DEFAULT}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "want NotFound, got %v", err)
		})

		It("deletes the account it created when it can't record it", func() {
			f := newFakeGitea(map[string]fakeResponse{
				getUser:                  {http.StatusNotFound, nil},
				createUsr:                {http.StatusCreated, g.User{ID: accountID, UserName: name, Email: email, IsActive: true}},
				"DELETE " + editUserPath: {http.StatusNoContent, nil},
			})
			defer f.Close()

			// Never created in the API server, so the patch recording the
			// account fails.
			err := syncFor(f, gitea127, nil).upsertUser(ctx, bot())
			Expect(err).To(MatchError(ContainSubstring("recording the bot's account")))
			w := f.writes()
			Expect(w).To(HaveLen(2))
			Expect(w[0].route).To(Equal(createUsr))
			Expect(w[1].route).To(Equal("DELETE " + editUserPath))
		})

		It("makes an existing bot restricted again", func() {
			f := newFakeGitea(map[string]fakeResponse{
				getUser:  {http.StatusOK, g.User{ID: accountID, UserName: name, Email: email, IsActive: true}},
				listKeys: {http.StatusOK, []*g.PublicKey{}},
				editUser: {http.StatusOK, g.User{UserName: name, Email: email, IsActive: true, Restricted: true}},
			})
			defer f.Close()

			Expect(syncFor(f, gitea127, nil).upsertUser(ctx, owned())).To(Succeed())
			w := f.writes()
			Expect(w).To(HaveLen(1))
			Expect(w[0].body).To(HaveKeyWithValue("restricted", true))
		})

		It("refuses an account it didn't create, and leaves it on deletion", func() {
			f := newFakeGitea(map[string]fakeResponse{
				getUser:  {http.StatusOK, account(map[string]any{"restricted": false})},
				listKeys: {http.StatusOK, []*g.PublicKey{}},
			})
			defer f.Close()

			for _, u := range []*hyperspikeiov1.User{bot(), func() *hyperspikeiov1.User {
				// One that created an account since deleted and replaced.
				u := owned()
				u.Annotations[botAccountAnnotation] = "7"
				return u
			}()} {
				s := syncFor(f, gitea127, nil)
				err := s.upsertUser(ctx, u)
				var refused *missingCapability
				Expect(errors.As(err, &refused)).To(BeTrue(), "got %v", err)
				Expect(refused.reason).To(Equal(reasonAccountExists))
				Expect(s.deleteUser(ctx, u)).To(Succeed())
			}
			Expect(f.writes()).To(BeEmpty())
		})

		It("leaves whether a person is restricted to the forge", func() {
			f := newFakeGitea(map[string]fakeResponse{
				getUser:  {http.StatusOK, g.User{UserName: name, Email: email, IsActive: true, Restricted: true}},
				listKeys: {http.StatusOK, []*g.PublicKey{}},
			})
			defer f.Close()

			person := bot()
			person.Spec.Bot = false
			Expect(syncFor(f, gitea127, nil).upsertUser(ctx, person)).To(Succeed())
			Expect(f.writes()).To(BeEmpty())
		})

		DescribeTable("gives the account the forge's bot type, on its own in the request",
			func(info forgeInfo, acct map[string]any, want map[string]any) {
				f := newFakeGitea(map[string]fakeResponse{
					getUser:  {http.StatusOK, acct},
					listKeys: {http.StatusOK, []*g.PublicKey{}},
					editUser: {http.StatusOK, echoRequest{}},
				})
				defer f.Close()

				Expect(syncFor(f, info, nil).upsertUser(ctx, owned())).To(Succeed())
				writes := f.writes()
				patches := make([]map[string]any, 0, len(writes))
				for _, w := range writes {
					patches = append(patches, w.body)
				}
				if want == nil {
					Expect(patches).To(BeEmpty())
					return
				}
				Expect(patches).To(ConsistOf(Equal(want)))
			},
			Entry("Gitea 28", gitea28,
				account(map[string]any{"type": "User"}), map[string]any{"type": "Bot"}),
			Entry("Gitea 28, already a bot", gitea28,
				account(map[string]any{"type": "Bot"}), nil),
			Entry("Forgejo 18", forgejo18,
				account(map[string]any{"is_bot": false}), map[string]any{"is_bot": true}),
			Entry("Forgejo 17, which can't set it", forgejo17,
				account(nil), nil),
		)

		DescribeTable("edits a bot's account without a login name or source where the forge has the bot type",
			func(info forgeInfo, acct map[string]any, wantLoginName bool) {
				f := newFakeGitea(map[string]fakeResponse{
					getUser:  {http.StatusOK, acct},
					listKeys: {http.StatusOK, []*g.PublicKey{}},
					editUser: {http.StatusOK, echoRequest{}},
				})
				defer f.Close()

				Expect(syncFor(f, info, nil).upsertUser(ctx, owned())).To(Succeed())
				w := f.writes()
				Expect(w).To(HaveLen(1))
				Expect(w[0].body).To(HaveKeyWithValue(emailField, email))
				if wantLoginName {
					// Older Gitea requires login_name.
					Expect(w[0].body).To(HaveKeyWithValue("login_name", name))
					return
				}
				Expect(w[0].body).NotTo(HaveKey("login_name"))
				Expect(w[0].body).NotTo(HaveKey("source_id"))
				Expect(w[0].body).NotTo(HaveKey("password"))
			},
			Entry("Gitea 28, already a bot", gitea28,
				account(map[string]any{"type": "Bot", emailField: "old@example.com"}), false),
			Entry("Forgejo 18, already a bot", forgejo18,
				account(map[string]any{"is_bot": true, emailField: "old@example.com"}), false),
			Entry("Gitea 1.27", gitea127,
				account(map[string]any{emailField: "old@example.com"}), true),
		)
	})

	Describe("tokens", func() {
		var instance *hyperspikeiov1.Forge
		BeforeEach(func() {
			instance = &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "bot-forge", Namespace: DEFAULT}}
			admin := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "bot-forge-admin", Namespace: DEFAULT},
				Data:       map[string][]byte{USERNAME: []byte("gitea"), PASSWORD: []byte("admin-pw")},
			}
			Expect(k8sClient.Create(ctx, admin)).To(Succeed())
			DeferCleanup(cleanup, ctx, admin)
		})

		It("mints them signed in as the admin on a forge the operator deploys", func() {
			f := newFakeGitea(nil)
			defer f.Close()
			var gotUser, gotPW string
			s := syncFor(f, gitea127, instance)
			s.basic = func(user, pw string) forgeCaller {
				gotUser, gotPW = user, pw
				return f.caller()
			}
			api, err := s.tokensFor(ctx, bot())
			Expect(err).NotTo(HaveOccurred())
			Expect(api).To(BeAssignableToTypeOf(adminTokens{}))
			Expect(api.(adminTokens).path).To(Equal(userTokens))
			Expect(gotUser).To(Equal("gitea"))
			Expect(gotPW).To(Equal("admin-pw"))
		})

		It("mints them with the admin token on Forgejo 16 and later, through a connection too", func() {
			f := newFakeGitea(nil)
			defer f.Close()
			api, err := syncFor(f, forgejo17, nil).tokensFor(ctx, bot())
			Expect(err).NotTo(HaveOccurred())
			Expect(api.(adminTokens).path).To(Equal(adminToks))
		})

		It("reports AdminPasswordRequired for a Gitea reached through a connection", func() {
			f := newFakeGitea(nil)
			defer f.Close()
			_, err := syncFor(f, gitea127, nil).tokensFor(ctx, bot())
			var missing *missingCapability
			Expect(errors.As(err, &missing)).To(BeTrue(), "got %v", err)
			Expect(missing.reason).To(Equal(reasonAdminPasswordRequired))

			// syncTokens records it without an error, so the User isn't
			// retried on a backoff.
			u := bot()
			u.Spec.Tokens = []hyperspikeiov1.AccessToken{{Name: botToken, Scopes: []string{writeRepository}}}
			s := syncFor(f, gitea127, nil)
			Expect(s.syncTokens(ctx, u)).To(Succeed())
			Expect(s.missing).To(MatchError(ContainSubstring("through a connection")))
			Expect(s.missing.reason).To(Equal(reasonAdminPasswordRequired))
			Expect(f.writes()).To(BeEmpty())

			// Ready says so, and the User checks again later, since an
			// upgrade of a forge behind a connection changes nothing watched.
			res := s.markSynced(u, nil)
			Expect(res.RequeueAfter).To(Equal(missingCapabilityRecheck))
			ready := meta.FindStatusCondition(u.Status.Conditions, conditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(reasonAdminPasswordRequired))

			// Another failure doesn't hide it.
			res = s.markSynced(u, errors.New("actions variables: boom"))
			Expect(res.RequeueAfter).To(Equal(missingCapabilityRecheck))
			ready = meta.FindStatusCondition(u.Status.Conditions, conditionReady)
			Expect(ready.Reason).To(Equal(reasonAdminPasswordRequired))
			Expect(ready.Message).To(SatisfyAll(ContainSubstring("boom"), ContainSubstring("through a connection")))
		})

		Context("through a connection with adminPasswordSecretRef", func() {
			const pwSecret = "conn-admin-pw"
			viaConnection := func() *hyperspikeiov1.User {
				u := bot()
				u.Spec.Instance = hyperspikeiov1.InstanceType{Connection: &hyperspikeiov1.GiteaConnection{
					URL:            "https://bots.example.org",
					TokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "conn-token"}, Key: "admin-token"},
					AdminPasswordSecretRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: pwSecret}, Key: PASSWORD},
				}}
				return u
			}
			BeforeEach(func() {
				s := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: pwSecret, Namespace: DEFAULT},
					Data:       map[string][]byte{PASSWORD: []byte("conn-pw")},
				}
				Expect(k8sClient.Create(ctx, s)).To(Succeed())
				DeferCleanup(cleanup, ctx, s)
			})

			It("mints them signed in as the admin the connection's token belongs to", func() {
				f := newFakeGitea(map[string]fakeResponse{
					"GET /api/v1/user": {status: http.StatusOK, body: map[string]any{"login": "operator-admin", "is_admin": true}},
				})
				defer f.Close()
				var gotUser, gotPW string
				s := syncFor(f, gitea127, nil)
				s.basic = func(user, pw string) forgeCaller {
					gotUser, gotPW = user, pw
					return f.caller()
				}
				api, err := s.tokensFor(ctx, viaConnection())
				Expect(err).NotTo(HaveOccurred())
				Expect(api.(adminTokens).path).To(Equal(userTokens))
				Expect(gotUser).To(Equal("operator-admin"))
				Expect(gotPW).To(Equal("conn-pw"))
			})

			It("reports AdminPasswordRequired when the token's account isn't a site admin", func() {
				f := newFakeGitea(map[string]fakeResponse{
					"GET /api/v1/user": {status: http.StatusOK, body: map[string]any{"login": "operator-admin", "is_admin": false}},
				})
				defer f.Close()
				s := syncFor(f, gitea127, nil)
				s.basic = func(string, string) forgeCaller {
					Fail("signed in as an account that isn't an admin")
					return nil
				}
				_, err := s.tokensFor(ctx, viaConnection())
				var missing *missingCapability
				Expect(errors.As(err, &missing)).To(BeTrue(), "got %v", err)
				Expect(missing.reason).To(Equal(reasonAdminPasswordRequired))
				Expect(missing.message).To(ContainSubstring("operator-admin"))
			})

			It("fails, to be retried, while the password Secret has no such key", func() {
				f := newFakeGitea(nil)
				defer f.Close()
				u := viaConnection()
				u.Spec.Instance.Connection.AdminPasswordSecretRef.Key = "nope"
				_, err := syncFor(f, gitea127, nil).tokensFor(ctx, u)
				Expect(err).To(MatchError(ContainSubstring("has no nope")))
				var missing *missingCapability
				Expect(errors.As(err, &missing)).To(BeFalse())
			})

			It("watches the password Secret", func() {
				Expect(userSecretRefs(viaConnection())).To(ContainElement(pwSecret))
			})
		})

		It("watches the admin Secret of a Forge the operator deploys only for a bot with tokens", func() {
			u := bot()
			Expect(botAdminSecretRefs(u)).To(BeEmpty())
			u.Spec.Tokens = []hyperspikeiov1.AccessToken{{Name: botToken, Scopes: []string{writeRepository}}}
			Expect(botAdminSecretRefs(u)).To(ConsistOf(DEFAULT + "/bot-forge-admin"))
			u.Spec.Instance.Namespace = forgesNamespace
			Expect(botAdminSecretRefs(u)).To(ConsistOf("forges/bot-forge-admin"))
			u.Spec.Bot = false
			Expect(botAdminSecretRefs(u)).To(BeEmpty())
		})

		It("creates a bot's token and writes it to the token Secret", func() {
			u := bot()
			u.Spec.Tokens = []hyperspikeiov1.AccessToken{{Name: botToken, Scopes: []string{"write:repository", "write:issue"}}}
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			DeferCleanup(cleanup, ctx, u)

			f := newFakeGitea(map[string]fakeResponse{
				"GET " + adminToks:  {http.StatusOK, []*g.AccessToken{}},
				"POST " + adminToks: {http.StatusCreated, g.AccessToken{ID: 7, Name: botToken, Token: "minted"}},
			})
			defer f.Close()

			Expect(syncFor(f, forgejo17, nil).syncTokens(ctx, u)).To(Succeed())
			w := f.writes()
			Expect(w).To(HaveLen(1))
			Expect(w[0].body).To(SatisfyAll(HaveLen(2), ContainElement(botToken),
				HaveKeyWithValue("scopes", []any{"write:repository", "write:issue"})))

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-agent-token", Namespace: DEFAULT}, secret)).To(Succeed())
			Expect(secret.Data).To(HaveKeyWithValue("token", []byte("minted")))
			Expect(secret.Annotations).To(HaveKeyWithValue(tokenIDAnnotation, "7"))
			Expect(u.Status.Tokens).To(ConsistOf(HaveField("ID", int64(7))))
		})
	})
})
