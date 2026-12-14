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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	g "code.gitea.io/sdk/gitea"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// reasonAdminPasswordRequired: a bot's tokens can't be minted, because the
// forge mints another user's tokens only for its admin signed in with a
// password, and the operator reaches it through a connection with a token
// and no admin password, or a token whose account isn't a site admin.
const reasonAdminPasswordRequired = "AdminPasswordRequired"

// reasonAccountExists: a bot's name is taken by an account the bot didn't
// create.
const reasonAccountExists = "AccountExists"

// botAccountAnnotation records the forge ID of the account a bot User
// created. A bot manages only that account: one that already existed may
// have a password, sessions, tokens or a login source someone else holds.
const botAccountAnnotation = "hyperspike.io/bot-account-id"

// ownsBotAccount reports whether the forge's account is the one the bot
// created.
func ownsBotAccount(user *hyperv1.User, acct *g.User) bool {
	return acct != nil && user.Annotations[botAccountAnnotation] == strconv.FormatInt(acct.ID, 10)
}

// recordBotAccount writes the ID of the account the bot just created onto
// the User. It is a patch without a resourceVersion, so a concurrent edit
// of the User can't make it fail and leave the bot locked out of its own
// account.
func (r *userSync) recordBotAccount(ctx context.Context, user *hyperv1.User, id int64) error {
	before := user.DeepCopy()
	if user.Annotations == nil {
		user.Annotations = map[string]string{}
	}
	user.Annotations[botAccountAnnotation] = strconv.FormatInt(id, 10)
	if err := r.Patch(ctx, user, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("recording the bot's account: %w", err)
	}
	return nil
}

// missingCapability is a forge or connection lacking what the spec needs,
// or a forge account the User may not manage.
// It isn't retried on a backoff: the User reports it and waits for its spec,
// the Forge or the connection to change, and checks again every
// missingCapabilityRecheck for a forge behind a connection being upgraded.
type missingCapability struct {
	reason  string
	message string
}

func (m *missingCapability) Error() string { return m.message }

// missingCapabilityRecheck is how often a User reporting a missingCapability
// asks the forge again. An upgrade of a forge the operator reaches through
// a connection changes nothing it watches.
const missingCapabilityRecheck = time.Hour

// botPasswordLength is the length of the random password a bot's account
// is created with, and which nobody keeps.
const botPasswordLength = 32

// tokenAPI lists, creates and deletes one user's access tokens.
type tokenAPI interface {
	list(ctx context.Context) (map[string]*g.AccessToken, error)
	// create makes a token, limited to repos ("owner/name") when there are
	// any.
	create(ctx context.Context, name string, scopes, repos []string) (*g.AccessToken, error)
	// remove deletes a token; one already gone is fine.
	remove(ctx context.Context, id int64) error
}

// adminTokens acts on a user's tokens at path: /api/v1/users/{name}/tokens,
// signed in as the user or the admin with a password, or Forgejo's
// /api/v1/admin/users/{name}/tokens, with the admin token. The SDK's token
// calls act only on the signed-in user, and can't limit a token to
// repositories.
type adminTokens struct {
	call forgeCaller
	path string
}

// tokenRepository is a repository in Forgejo's CreateAccessTokenOption.
type tokenRepository struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

func (t adminTokens) list(ctx context.Context) (map[string]*g.AccessToken, error) {
	tokens := map[string]*g.AccessToken{}
	for page := 1; ; page++ {
		var batch []*g.AccessToken
		if _, err := t.call(ctx, http.MethodGet, fmt.Sprintf("%s?page=%d&limit=%d", t.path, page, giteaPageSize),
			nil, &batch); err != nil {
			return nil, fmt.Errorf("listing access tokens: %w", err)
		}
		for _, tok := range batch {
			tokens[tok.Name] = tok
		}
		if len(batch) < giteaPageSize {
			return tokens, nil
		}
	}
}

func (t adminTokens) create(ctx context.Context, name string, scopes, repos []string) (*g.AccessToken, error) {
	body := map[string]any{"name": name, "scopes": scopes}
	if len(repos) > 0 {
		limit := make([]tokenRepository, 0, len(repos))
		for _, r := range repos {
			owner, repo, _ := strings.Cut(r, "/")
			limit = append(limit, tokenRepository{Owner: owner, Name: repo})
		}
		body["repositories"] = limit
	}
	created := &g.AccessToken{}
	if _, err := t.call(ctx, http.MethodPost, t.path, body, created); err != nil {
		return nil, err
	}
	if created.Token == "" {
		return nil, fmt.Errorf("the forge returned no token from %s", t.path)
	}
	return created, nil
}

func (t adminTokens) remove(ctx context.Context, id int64) error {
	status, err := t.call(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", t.path, id), nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// forgeInfo is the forge's version and capabilities, asked for once per
// reconcile and only when a bot needs them.
func (r *userSync) forgeInfo() (forgeInfo, error) {
	if r.forge == nil {
		f, err := detectForge(r.h)
		if err != nil {
			return forgeInfo{}, err
		}
		r.forge = &f
	}
	return *r.forge, nil
}

// caller sends the API calls the SDK lacks, as the admin.
func (r *userSync) caller() forgeCaller {
	if r.api == nil {
		r.api = callerFor(r.h)
	}
	return r.api
}

// tokensFor returns the API for the user's tokens. A person's are created
// signed in as them, with the password from their Secret, since the forges
// refuse token creation through a token, Sudo included. A bot has no
// password anyone knows, so its tokens are minted by the admin: through
// Forgejo's admin token API where it has one, and otherwise signed in as
// the admin with the password from the <forge>-admin Secret, or for a forge
// reached through a connection, from its adminPasswordSecretRef.
func (r *userSync) tokensFor(ctx context.Context, user *hyperv1.User) (tokenAPI, error) {
	path := "/api/v1/users/" + url.PathEscape(user.Name) + "/tokens"
	if !user.Spec.Bot {
		pw, err := r.existingPassword(ctx, user)
		if err != nil {
			return nil, err
		}
		return adminTokens{call: r.signedIn(user.Name, pw), path: path}, nil
	}
	f, err := r.forgeInfo()
	if err != nil {
		return nil, err
	}
	if f.adminTokenAPI {
		return adminTokens{call: r.caller(), path: "/api/v1/admin/users/" + url.PathEscape(user.Name) + "/tokens"}, nil
	}
	git := r.h.Instance
	if git == nil {
		return r.connectionAdminTokens(ctx, user, f, path)
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: git.Name + "-admin", Namespace: git.Namespace}, secret); err != nil {
		return nil, fmt.Errorf("reading the forge's admin Secret: %w", err)
	}
	admin, pw := string(secret.Data[USERNAME]), string(secret.Data[PASSWORD])
	if admin == "" || pw == "" {
		return nil, fmt.Errorf("the Secret %s-admin has no %s or %s", git.Name, USERNAME, PASSWORD)
	}
	return adminTokens{call: r.signedIn(admin, pw), path: path}, nil
}

// connectionAdminTokens returns the token API for a bot on a forge reached
// through a connection that can't mint tokens with the connection's token:
// signed in as the admin that token belongs to, with the password from the
// connection's adminPasswordSecretRef. The admin is whoever the token says
// it is, so the password can't be used as some other account.
func (r *userSync) connectionAdminTokens(ctx context.Context, user *hyperv1.User, f forgeInfo,
	path string) (tokenAPI, error) {
	forge := "Gitea"
	if f.forgejo {
		forge = "Forgejo"
	}
	conn := user.Spec.Instance.Connection
	if conn == nil || conn.AdminPasswordSecretRef == nil {
		return nil, &missingCapability{reason: reasonAdminPasswordRequired, message: fmt.Sprintf(
			"%s %s mints a bot's tokens only for its admin signed in with a password, and the operator reaches it "+
				"through a connection with a token; set the connection's adminPasswordSecretRef, "+
				"or use Forgejo 16 or later, which mints them with the token", forge, f.version)}
	}
	ref := conn.AdminPasswordSecretRef
	secret := &corev1.Secret{}
	ns := refNamespace(user.Spec.Instance.Namespace, user.Namespace)
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: ns}, secret); err != nil {
		return nil, fmt.Errorf("reading the connection's admin password: %w", err)
	}
	pw := string(secret.Data[ref.Key])
	if pw == "" {
		return nil, fmt.Errorf("the Secret %s has no %s for the connection's admin password", ref.Name, ref.Key)
	}
	var admin struct {
		Login   string `json:"login"`
		IsAdmin bool   `json:"is_admin"`
	}
	if _, err := r.caller()(ctx, http.MethodGet, "/api/v1/user", nil, &admin); err != nil {
		return nil, fmt.Errorf("asking whose the connection's token is: %w", err)
	}
	if admin.Login == "" {
		return nil, errors.New("the forge didn't say whose the connection's token is")
	}
	if !admin.IsAdmin {
		return nil, &missingCapability{reason: reasonAdminPasswordRequired, message: fmt.Sprintf(
			"the connection's token belongs to %s, who isn't a site administrator of %s %s, "+
				"so it can't mint a bot's tokens", admin.Login, forge, f.version)}
	}
	return adminTokens{call: r.signedIn(admin.Login, pw), path: path}, nil
}

// signedIn returns a forgeCaller signed in to the forge as user with
// password.
func (r *userSync) signedIn(user, password string) forgeCaller {
	if r.basic != nil {
		return r.basic(user, password)
	}
	do := r.h.DoAs(user, password)
	return func(ctx context.Context, method, path string, in, out any) (int, error) {
		return doJSON(ctx, do, r.h.URL(), method, path, in, out)
	}
}

// forgeAccount is the part of the forge's user the SDK doesn't read: the
// bot type, as Gitea 28 ("type") and Forgejo 18 ("is_bot") report it.
type forgeAccount struct {
	Type  string `json:"type"`
	IsBot bool   `json:"is_bot"`
}

const giteaUserTypeBot = "Bot"

// syncBotType gives a bot's account the forge's bot type, where the forge
// has one, and gives it back if it was changed in the web UI. Gitea refuses
// a password, login source or login name in the request that sets it, so
// the request carries the type alone.
func (r *userSync) syncBotType(ctx context.Context, user *hyperv1.User) error {
	f, err := r.forgeInfo()
	if err != nil || !f.botType {
		return err
	}
	name := url.PathEscape(user.Name)
	var acct forgeAccount
	if _, err := r.caller()(ctx, http.MethodGet, "/api/v1/users/"+name, nil, &acct); err != nil {
		return fmt.Errorf("reading the account's type: %w", err)
	}
	var patch map[string]any
	switch {
	case f.forgejo && !acct.IsBot:
		patch = map[string]any{"is_bot": true}
	case !f.forgejo && acct.Type != giteaUserTypeBot:
		patch = map[string]any{"type": giteaUserTypeBot}
	default:
		return nil
	}
	if _, err := r.caller()(ctx, http.MethodPatch, "/api/v1/admin/users/"+name, patch, nil); err != nil {
		return fmt.Errorf("making the account a bot: %w", err)
	}
	return nil
}

// editUser sends an admin edit of the user's account. On a forge with the
// bot type, a bot's edit leaves out login_name and source_id, and an empty
// password: Gitea 28 refuses them in a request that sets the bot type, a
// bot has no login name or source of its own, and those releases, like
// Forgejo, no longer require them. Older Gitea requires login_name, so
// everyone else's edit goes through the SDK unchanged.
func (r *userSync) editUser(ctx context.Context, user *hyperv1.User, opt g.EditUserOption) error {
	if user.Spec.Bot {
		f, err := r.forgeInfo()
		if err != nil {
			return err
		}
		if f.botType {
			body, err := json.Marshal(opt) // #nosec G117 -- the password is dropped below, and never set
			if err != nil {
				return err
			}
			patch := map[string]any{}
			if err := json.Unmarshal(body, &patch); err != nil {
				return err
			}
			for _, k := range []string{"login_name", "source_id", "password"} {
				delete(patch, k)
			}
			for k, v := range patch {
				if v == nil {
					delete(patch, k)
				}
			}
			_, err = r.caller()(ctx, http.MethodPatch, "/api/v1/admin/users/"+url.PathEscape(user.Name), patch, nil)
			return err
		}
	}
	_, err := r.h.AdminEditUser(user.Name, opt)
	return err
}

// botAdminSecretField indexes Users by the <forge>-admin Secret their bot
// tokens are minted with, as namespace/name.
const botAdminSecretField = ".spec.botAdminSecret" // #nosec G101 -- an index name, not a credential

// botAdminSecretRefs lists the <forge>-admin Secret a bot User with tokens
// on a Forge the operator deploys reads, so an admin password set or changed
// after the User mints its tokens straight away. Forgejo with the admin
// token API doesn't read it, but which forge it is isn't known here.
func botAdminSecretRefs(obj client.Object) []string {
	user, ok := obj.(*hyperv1.User)
	if !ok || !user.Spec.Bot || len(user.Spec.Tokens) == 0 ||
		user.Spec.Instance.Connection != nil || user.Spec.Instance.Name == "" {
		return nil
	}
	key := instanceKey(user.Spec.Instance, user.Namespace)
	return []string{key.Namespace + "/" + key.Name + "-admin"}
}

// botAdminSecretReferrers maps a Secret to the bot Users that mint their
// tokens with it.
func botAdminSecretReferrers(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, secret client.Object) []reconcile.Request {
		users := &hyperv1.UserList{}
		if err := c.List(ctx, users,
			client.MatchingFields{botAdminSecretField: secret.GetNamespace() + "/" + secret.GetName()}); err != nil {
			log.FromContext(ctx).Error(err, "listing bots that mint tokens with a secret",
				"secret", client.ObjectKeyFromObject(secret))
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(users.Items))
		for i := range users.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&users.Items[i])})
		}
		return reqs
	}
}
