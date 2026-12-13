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
	"net/http"
	"slices"
	"testing"
	"time"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

func TestTokenFamily(t *testing.T) {
	existing := map[string]*g.AccessToken{
		botToken:           {ID: 1, Name: botToken},
		"agent-1796572800": {ID: 2, Name: "agent-1796572800"},
		"agent-2":          {ID: 3, Name: "agent-2"},                // made by hand
		"agent-x":          {ID: 4, Name: "agent-x"},                // another spec token
		"agent-1796572900": {ID: 5, Name: "agent-1796572900"},       // a spec token of its own
		"agentx-179657280": {ID: 6, Name: "agentx-179657280"},       // another prefix
		"agent-x-17965728": {ID: 7, Name: "agent-x-1796572800-ish"}, // not a time
	}
	other := map[string]bool{botToken: true, "agent-x": true, "agent-1796572900": true}
	family := tokenFamily(existing, botToken, other)
	ids := make([]int64, 0, len(family))
	for _, tok := range family {
		ids = append(ids, tok.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []int64{1, 2}) {
		t.Errorf("family of agent = %v, want [1 2]", ids)
	}
}

func TestPlanToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	name := func(ago time.Duration) string {
		return versionedTokenName(&hyperv1.AccessToken{Name: botToken}, now.Add(-ago))
	}
	scopes := []string{writeRepository}
	rotating := func(hours, grace int32) *hyperv1.AccessToken {
		tok := &hyperv1.AccessToken{Name: botToken, Scopes: scopes, RotateAfterHours: &hours}
		if grace >= 0 {
			tok.GracePeriodMinutes = &grace
		}
		return tok
	}
	plain := &hyperv1.AccessToken{Name: botToken, Scopes: scopes}
	held := func(id int64) heldToken { return heldToken{ok: true, id: id, scopes: scopes} }
	tok := func(id int64, n string) *g.AccessToken { return &g.AccessToken{ID: id, Name: n} }

	tests := []struct {
		name   string
		spec   *hyperv1.AccessToken
		family []*g.AccessToken
		held   heldToken
		want   tokenPlan
	}{
		{
			name:   "a plain token that matches is kept",
			spec:   plain,
			family: []*g.AccessToken{tok(1, botToken)},
			held:   held(1),
			want:   tokenPlan{keep: tok(1, botToken)},
		},
		{
			name:   "a plain token whose scopes changed is replaced at once",
			spec:   plain,
			family: []*g.AccessToken{tok(1, botToken)},
			held:   heldToken{ok: true, id: 1, scopes: []string{readRepository}},
			want:   tokenPlan{revoke: []int64{1}, create: botToken},
		},
		{
			name:   "rotated tokens left after rotation is turned off are revoked",
			spec:   plain,
			family: []*g.AccessToken{tok(1, botToken), tok(2, name(time.Hour))},
			held:   held(1),
			want:   tokenPlan{keep: tok(1, botToken), revoke: []int64{2}},
		},
		{
			name:   "a young rotating token is kept until it is due",
			spec:   rotating(24, -1),
			family: []*g.AccessToken{tok(1, name(time.Hour))},
			held:   held(1),
			want:   tokenPlan{keep: tok(1, name(time.Hour)), keepCreated: now.Add(-time.Hour), wake: now.Add(23 * time.Hour)},
		},
		{
			name:   "a due token is replaced and stays for the default grace period",
			spec:   rotating(24, -1),
			family: []*g.AccessToken{tok(1, name(24*time.Hour))},
			held:   held(1),
			want:   tokenPlan{create: name(0), wake: now.Add(time.Hour)},
		},
		{
			name:   "a replaced token stays until the grace period after its replacement",
			spec:   rotating(24, 90),
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(time.Hour))},
			held:   held(2),
			want:   tokenPlan{keep: tok(2, name(time.Hour)), keepCreated: now.Add(-time.Hour), wake: now.Add(30 * time.Minute)},
		},
		{
			name:   "a replaced token is revoked once the grace period is over",
			spec:   rotating(24, 30),
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(time.Hour))},
			held:   held(2),
			want:   tokenPlan{keep: tok(2, name(time.Hour)), keepCreated: now.Add(-time.Hour), revoke: []int64{1}, wake: now.Add(23 * time.Hour)},
		},
		{
			name:   "a deleted Secret revokes every token at once",
			spec:   rotating(24, 90),
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(time.Hour))},
			held:   heldToken{},
			want:   tokenPlan{revoke: []int64{1, 2}, create: name(0), wake: now.Add(24 * time.Hour)},
		},
		{
			name:   "a lost status write: the Secret's token is current",
			spec:   rotating(24, 90),
			family: []*g.AccessToken{tok(1, name(2*time.Hour)), tok(2, name(time.Hour))},
			held:   held(2),
			want:   tokenPlan{keep: tok(2, name(time.Hour)), keepCreated: now.Add(-time.Hour), wake: now.Add(30 * time.Minute)},
		},
		{
			name: "a failed Secret write: the token it still holds is current and the new one is gone",
			spec: rotating(24, 90),
			// The new token was deleted after the write failed, so the forge
			// has only the one the Secret holds, now due.
			family: []*g.AccessToken{tok(1, name(24*time.Hour))},
			held:   held(1),
			want:   tokenPlan{create: name(0), wake: now.Add(90 * time.Minute)},
		},
		{
			name: "a scope change mid-grace keeps the earlier tokens, each for its own grace period",
			spec: rotating(24, 60),
			// 1 was replaced by 2 ten minutes ago, and has 50 minutes left;
			// 2 is replaced now.
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(10*time.Minute))},
			held:   heldToken{ok: true, id: 2, scopes: []string{readRepository}},
			want:   tokenPlan{create: name(0), wake: now.Add(50 * time.Minute)},
		},
		{
			name:   "a scope change revokes an earlier token whose grace period is over",
			spec:   rotating(24, 60),
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(2*time.Hour))},
			held:   heldToken{ok: true, id: 2, scopes: []string{readRepository}},
			want:   tokenPlan{revoke: []int64{1}, create: name(0), wake: now.Add(time.Hour)},
		},
		{
			name: "each replaced token's grace period runs from its own replacement",
			spec: rotating(24, 60),
			// 1 was replaced by 2 forty minutes ago, 2 by 3 ten minutes ago.
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(40*time.Minute)), tok(3, name(10*time.Minute))},
			held:   held(3),
			want:   tokenPlan{keep: tok(3, name(10*time.Minute)), keepCreated: now.Add(-10 * time.Minute), wake: now.Add(20 * time.Minute)},
		},
		{
			name:   "a replaced token past its own grace period goes while a later one stays",
			spec:   rotating(24, 60),
			family: []*g.AccessToken{tok(1, name(25*time.Hour)), tok(2, name(70*time.Minute)), tok(3, name(10*time.Minute))},
			held:   held(3),
			want:   tokenPlan{keep: tok(3, name(10*time.Minute)), keepCreated: now.Add(-10 * time.Minute), revoke: []int64{1}, wake: now.Add(50 * time.Minute)},
		},
		{
			name:   "turning rotation on replaces the plain token, which stays for the grace period",
			spec:   rotating(24, -1),
			family: []*g.AccessToken{tok(1, botToken)},
			held:   held(1),
			want:   tokenPlan{create: name(0), wake: now.Add(time.Hour)},
		},
		{
			name:   "a new token needing the name of one made this second replaces it",
			spec:   rotating(24, 60),
			family: []*g.AccessToken{tok(1, name(0))},
			held:   heldToken{ok: true, id: 1, scopes: []string{readRepository}},
			want:   tokenPlan{revoke: []int64{1}, create: name(0), wake: now.Add(24 * time.Hour)},
		},
		{
			name:   "with no grace period the replaced token goes once the Secret has the new one",
			spec:   rotating(24, 0),
			family: []*g.AccessToken{tok(1, name(24*time.Hour))},
			held:   held(1),
			want:   tokenPlan{create: name(0), retire: []int64{1}, wake: now.Add(24 * time.Hour)},
		},
		{
			name:   "a grace period without rotation keeps the replaced token after a scope change",
			spec:   &hyperv1.AccessToken{Name: botToken, Scopes: scopes, GracePeriodMinutes: new(int32(15))},
			family: []*g.AccessToken{tok(1, botToken)},
			held:   heldToken{ok: true, id: 1, scopes: []string{readRepository}},
			want:   tokenPlan{create: name(0), wake: now.Add(15 * time.Minute)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planToken(now, tt.spec, tt.family, tt.held)
			slices.Sort(got.revoke)
			if !samePlan(got, tt.want) {
				t.Errorf("planToken =\n  %+v\nwant\n  %+v", describePlan(got), describePlan(tt.want))
			}
		})
	}
}

// samePlan compares plans by the IDs of the tokens they keep.
func samePlan(a, b tokenPlan) bool {
	keepID := func(p tokenPlan) int64 {
		if p.keep == nil {
			return 0
		}
		return p.keep.ID
	}
	return keepID(a) == keepID(b) && a.keepCreated.Equal(b.keepCreated) && a.create == b.create &&
		slices.Equal(a.revoke, b.revoke) && slices.Equal(a.retire, b.retire) && a.wake.Equal(b.wake)
}

func describePlan(p tokenPlan) map[string]any {
	d := map[string]any{"create": p.create, "revoke": p.revoke, "retire": p.retire, "wake": p.wake, "keepCreated": p.keepCreated}
	if p.keep != nil {
		d["keep"] = p.keep.ID
	}
	return d
}

var _ = Describe("User token rotation", func() {
	ctx := context.Background()
	const (
		name      = "rotating-bot"
		adminToks = "/api/v1/admin/users/" + name + "/tokens"
		secret    = name + "-agent-token"
	)
	forgejo17 := newForgeInfo("17.0.2+gitea-1.22.0")
	bot := func(tok hyperv1.AccessToken) *hyperv1.User {
		return &hyperv1.User{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{
				Bot:      true,
				Email:    name + "@noreply.example.com",
				Instance: hyperv1.InstanceType{Name: "rotation-forge"},
				Tokens:   []hyperv1.AccessToken{tok},
			},
		}
	}
	syncAt := func(f *fakeGitea, now time.Time) *userSync {
		return &userSync{
			UserReconciler: &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
				Now: func() time.Time { return now }},
			h:     &hclient.Client{Client: f.client()},
			api:   f.caller(),
			forge: &forgejo17,
		}
	}
	routes := func(f *fakeGitea) []string {
		w := f.writes()
		out := make([]string, 0, len(w))
		for _, r := range w {
			out = append(out, r.route)
		}
		return out
	}
	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: DEFAULT}})
	})

	It("refuses a grace period as long as the rotation", func() {
		u := bot(hyperv1.AccessToken{Name: botToken, Scopes: []string{writeRepository},
			RotateAfterHours: new(int32(1)), GracePeriodMinutes: new(int32(60))})
		err := k8sClient.Create(ctx, u)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "want Invalid, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("gracePeriodMinutes must be shorter than rotateAfterHours")))
	})

	It("rotates the token, keeps the old one for the grace period, then revokes it", func() {
		u := bot(hyperv1.AccessToken{Name: botToken, Scopes: []string{writeRepository}, RotateAfterHours: new(int32(24))})
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(cleanup, ctx, u)
		t0 := time.Unix(1_800_000_000, 0)
		first, second := "agent-1800000000", "agent-1800086400"

		By("creating the first token, named with its time")
		f := newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:  {http.StatusOK, []*g.AccessToken{}},
			"POST " + adminToks: {http.StatusCreated, g.AccessToken{ID: 7, Name: first, Token: "one"}},
		})
		defer f.Close()
		s := syncAt(f, t0)
		Expect(s.syncTokens(ctx, u)).To(Succeed())
		Expect(f.writes()[0].body).To(HaveKeyWithValue("name", first))
		Expect(s.wake).To(BeTemporally("==", t0.Add(24*time.Hour)))
		Expect(u.Status.Tokens).To(ConsistOf(SatisfyAll(
			HaveField("Name", botToken), HaveField("ID", int64(7)),
			HaveField("CreatedAt.Time", BeTemporally("==", t0)),
			HaveField("RotatesAt.Time", BeTemporally("==", t0.Add(24*time.Hour))))))

		By("replacing it when it is due, writing the Secret in place")
		t1 := t0.Add(24 * time.Hour)
		f = newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:  {http.StatusOK, []*g.AccessToken{{ID: 7, Name: first}}},
			"POST " + adminToks: {http.StatusCreated, g.AccessToken{ID: 8, Name: second, Token: "two"}},
		})
		defer f.Close()
		s = syncAt(f, t1)
		Expect(s.syncTokens(ctx, u)).To(Succeed())
		Expect(routes(f)).To(Equal([]string{"POST " + adminToks}), "the old token stays")
		Expect(s.wake).To(BeTemporally("==", t1.Add(defaultTokenGracePeriod)))
		held := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: secret, Namespace: DEFAULT}, held)).To(Succeed())
		Expect(held.Data).To(HaveKeyWithValue("token", []byte("two")))
		Expect(held.Annotations).To(HaveKeyWithValue(tokenIDAnnotation, "8"))

		By("keeping the old token until the grace period is over")
		f = newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks: {http.StatusOK, []*g.AccessToken{{ID: 7, Name: first}, {ID: 8, Name: second}}},
		})
		defer f.Close()
		Expect(syncAt(f, t1.Add(30*time.Minute)).syncTokens(ctx, u)).To(Succeed())
		Expect(f.writes()).To(BeEmpty())

		By("revoking it then")
		f = newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:           {http.StatusOK, []*g.AccessToken{{ID: 7, Name: first}, {ID: 8, Name: second}}},
			"DELETE " + adminToks + "/7": {http.StatusNoContent, nil},
		})
		defer f.Close()
		s = syncAt(f, t1.Add(time.Hour))
		Expect(s.syncTokens(ctx, u)).To(Succeed())
		Expect(routes(f)).To(Equal([]string{"DELETE " + adminToks + "/7"}))
		Expect(s.wake).To(BeTemporally("==", t1.Add(24*time.Hour)))

		By("revoking every token of the spec token when the User goes")
		f = newFakeGitea(map[string]fakeResponse{
			"GET " + adminToks:           {http.StatusOK, []*g.AccessToken{{ID: 7, Name: first}, {ID: 8, Name: second}}},
			"DELETE " + adminToks + "/7": {http.StatusNoContent, nil},
			"DELETE " + adminToks + "/8": {http.StatusNoContent, nil},
		})
		defer f.Close()
		Expect(syncAt(f, t1.Add(time.Hour)).revokeTokens(ctx, u)).To(Succeed())
		Expect(routes(f)).To(ConsistOf("DELETE "+adminToks+"/7", "DELETE "+adminToks+"/8"))
	})
})
