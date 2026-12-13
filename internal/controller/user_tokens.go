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
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	g "code.gitea.io/sdk/gitea"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Annotations on a token Secret recording which forge token it holds, so a
// token is recognised from its Secret even when the User's status lags
// behind, as it does while a status write is retried.
const (
	tokenIDAnnotation           = "hyperspike.io/token-id"
	tokenScopesAnnotation       = "hyperspike.io/token-scopes"
	tokenRepositoriesAnnotation = "hyperspike.io/token-repositories"
)

// reasonTokenRepositoriesUnsupported: a token is limited to repositories,
// which the forge can't do.
const reasonTokenRepositoriesUnsupported = "TokenRepositoriesUnsupported" // #nosec G101 -- a condition reason, not a credential

// tokenSecretName is the Secret an access token is written to.
func tokenSecretName(user *hyperv1.User, t *hyperv1.AccessToken) string {
	if t.SecretName != "" {
		return t.SecretName
	}
	return user.Name + "-" + t.Name + "-token"
}

// existingPassword reads the user's password from its Secret. Unlike
// password, it doesn't create the Secret: a new random password wouldn't be
// the account's.
func (r *UserReconciler) existingPassword(ctx context.Context, user *hyperv1.User) (string, error) {
	name, key := passwordRef(user)
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: user.Namespace}, secret); err != nil {
		return "", fmt.Errorf("reading the password secret %s: %w", name, err)
	}
	pw, ok := secret.Data[key]
	if !ok || len(pw) == 0 {
		return "", fmt.Errorf("the password secret %s has no key %q", name, key)
	}
	return string(pw), nil
}

// heldToken is the forge token a token Secret holds.
type heldToken struct {
	// ok is set when the Secret exists and holds a token.
	ok bool
	// id, scopes and repos are what the Secret's annotations record; id is
	// 0 when they record nothing.
	id     int64
	scopes []string
	repos  []string
}

// tokenSecret reads a token Secret, reporting the token it holds. One that
// exists but doesn't belong to the User is an error, so the operator never
// overwrites a Secret it didn't create.
func (r *UserReconciler) tokenSecret(ctx context.Context, user *hyperv1.User, name string) (heldToken, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: user.Namespace}, secret)
	if apierrors.IsNotFound(err) {
		return heldToken{}, nil
	}
	if err != nil {
		return heldToken{}, err
	}
	if !metav1.IsControlledBy(secret, user) {
		return heldToken{}, fmt.Errorf("secret %s exists and doesn't belong to the user", name)
	}
	held := heldToken{ok: len(secret.Data["token"]) > 0}
	if id, err := strconv.ParseInt(secret.Annotations[tokenIDAnnotation], 10, 64); err == nil {
		held.id = id
		if s := secret.Annotations[tokenScopesAnnotation]; s != "" {
			held.scopes = strings.Split(s, ",")
		}
		if s := secret.Annotations[tokenRepositoriesAnnotation]; s != "" {
			held.repos = strings.Split(s, ",")
		}
	}
	return held, nil
}

// duplicateTokenSecrets returns the Secret names more than one of the
// user's tokens would be written to; each would overwrite the other.
func duplicateTokenSecrets(user *hyperv1.User) map[string]bool {
	seen := map[string]bool{}
	dup := map[string]bool{}
	for i := range user.Spec.Tokens {
		name := tokenSecretName(user, &user.Spec.Tokens[i])
		if seen[name] {
			dup[name] = true
		}
		seen[name] = true
	}
	return dup
}

// syncTokens creates the spec's access tokens and writes each to its
// Secret. The forge shows a token only when it creates it, so a token is
// replaced, the old one deleted, when its Secret is gone, when the forge no
// longer has it, or when its scopes or Secret change. Tokens the spec drops
// are deleted with their Secrets.
func (r *userSync) syncTokens(ctx context.Context, user *hyperv1.User) error {
	if len(user.Spec.Tokens) == 0 && len(user.Status.Tokens) == 0 {
		return nil
	}
	h, err := r.tokensFor(ctx, user)
	if missing, ok := errors.AsType[*missingCapability](err); ok {
		r.missing = missing
		return nil
	}
	if err != nil {
		return err
	}
	existing, err := h.list(ctx)
	if err != nil {
		return err
	}

	limited, err := r.repoLimitedTokens(user)
	if err != nil {
		return err
	}

	var errs []error
	var unsupported []string
	dup := duplicateTokenSecrets(user)
	other := map[string]bool{}
	for _, t := range user.Spec.Tokens {
		other[t.Name] = true
	}
	for i := range user.Spec.Tokens {
		t := &user.Spec.Tokens[i]
		if name := tokenSecretName(user, t); dup[name] {
			errs = append(errs, fmt.Errorf("access token %s: secret %s is also another token's", t.Name, name))
			continue
		}
		if len(t.Repositories) > 0 && !limited {
			// A broader token than the spec allows would fail open, so one
			// created before repositories were added goes.
			unsupported = append(unsupported, t.Name)
			if err := r.dropToken(ctx, h, user, t, existing, other); err != nil {
				errs = append(errs, fmt.Errorf("access token %s: %w", t.Name, err))
			}
			continue
		}
		if err := r.syncToken(ctx, h, user, t, existing, other); err != nil {
			errs = append(errs, fmt.Errorf("access token %s: %w", user.Spec.Tokens[i].Name, err))
		}
	}
	user.Status.Tokens = slices.DeleteFunc(user.Status.Tokens, func(st hyperv1.AccessTokenStatus) bool {
		if slices.ContainsFunc(user.Spec.Tokens, func(t hyperv1.AccessToken) bool { return t.Name == st.Name }) {
			return false
		}
		if err := r.revokeToken(ctx, h, user, st, existing, other); err != nil {
			errs = append(errs, fmt.Errorf("access token %s: %w", st.Name, err))
			return false
		}
		return true
	})
	if len(user.Status.Tokens) == 0 {
		user.Status.Tokens = nil
	}
	if len(unsupported) > 0 && r.missing == nil {
		r.missing = &missingCapability{reason: reasonTokenRepositoriesUnsupported, message: fmt.Sprintf(
			"the forge can't limit a token to repositories, which needs Forgejo 15 or later, so these tokens "+
				"aren't created: %s", strings.Join(unsupported, ", "))}
	}
	return errors.Join(errs...)
}

// repoLimitedTokens reports whether the forge can limit a token to
// repositories, asking it only when one of the user's tokens is.
func (r *userSync) repoLimitedTokens(user *hyperv1.User) (bool, error) {
	if !slices.ContainsFunc(user.Spec.Tokens, func(t hyperv1.AccessToken) bool { return len(t.Repositories) > 0 }) {
		return true, nil
	}
	f, err := r.forgeInfo()
	if err != nil {
		return false, err
	}
	return f.repoLimitedTokens, nil
}

// dropToken revokes a spec token the forge can't create as asked, with its
// Secret, and forgets it.
func (r *userSync) dropToken(ctx context.Context, h tokenAPI, user *hyperv1.User, t *hyperv1.AccessToken,
	existing map[string]*g.AccessToken, other map[string]bool) error {
	st := hyperv1.AccessTokenStatus{Name: t.Name, SecretName: tokenSecretName(user, t)}
	i := slices.IndexFunc(user.Status.Tokens, func(s hyperv1.AccessTokenStatus) bool { return s.Name == t.Name })
	if i >= 0 {
		st = user.Status.Tokens[i]
	}
	if err := r.revokeToken(ctx, h, user, st, existing, other); err != nil {
		return err
	}
	if st.SecretName != tokenSecretName(user, t) {
		if err := r.deleteTokenSecret(ctx, user, tokenSecretName(user, t)); err != nil {
			return err
		}
	}
	if i >= 0 {
		user.Status.Tokens = slices.Delete(user.Status.Tokens, i, i+1)
	}
	return nil
}

// syncToken creates spec token t, or keeps the one its Secret holds, as
// planToken decides, and records it in the status.
func (r *userSync) syncToken(ctx context.Context, h tokenAPI, user *hyperv1.User, t *hyperv1.AccessToken,
	existing map[string]*g.AccessToken, other map[string]bool) error {
	secretName := tokenSecretName(user, t)
	i := slices.IndexFunc(user.Status.Tokens, func(st hyperv1.AccessTokenStatus) bool { return st.Name == t.Name })
	var st *hyperv1.AccessTokenStatus
	if i >= 0 {
		st = &user.Status.Tokens[i]
	}
	held, err := r.tokenSecret(ctx, user, secretName)
	if err != nil {
		return err
	}
	// A Secret written before the annotations existed holds the token the
	// status records.
	if held.ok && held.id == 0 && st != nil && st.SecretName == secretName && len(t.Repositories) == 0 {
		held.id, held.scopes = st.ID, st.Scopes
	}

	now := r.clock()
	plan := planToken(now, t, tokenFamily(existing, t.Name, other), held)
	r.wakeAt(plan.wake)
	if err := removeTokens(ctx, h, existing, plan.revoke); err != nil {
		return fmt.Errorf("deleting an old token: %w", err)
	}

	var entry hyperv1.AccessTokenStatus
	if plan.keep != nil {
		entry = tokenStatus(t, plan.keep.ID, secretName, plan.keepCreated)
		if entry.CreatedAt == nil && st != nil && st.ID == plan.keep.ID {
			entry.CreatedAt = st.CreatedAt
		}
	} else {
		created, err := h.create(ctx, plan.create, t.Scopes, t.Repositories)
		if err != nil {
			return fmt.Errorf("creating: %w", err)
		}
		if err := r.writeTokenSecret(ctx, user, secretName, created, t); err != nil {
			// The token can't be shown again; don't leave it behind. The
			// one the Secret holds stays current.
			_ = h.remove(ctx, created.ID)
			return fmt.Errorf("writing secret %s: %w", secretName, err)
		}
		log.FromContext(ctx).Info("created access token", "user", user.Name, "token", plan.create, "secret", secretName)
		existing[plan.create] = created
		if err := removeTokens(ctx, h, existing, plan.retire); err != nil {
			return fmt.Errorf("deleting the replaced token: %w", err)
		}
		entry = tokenStatus(t, created.ID, secretName, now)
	}

	if st != nil && st.SecretName != "" && st.SecretName != secretName {
		if err := r.deleteTokenSecret(ctx, user, st.SecretName); err != nil {
			return err
		}
	}
	if st != nil {
		*st = entry
	} else {
		user.Status.Tokens = append(user.Status.Tokens, entry)
	}
	return nil
}

// removeTokens deletes the forge's tokens ids, and forgets them in
// existing.
func removeTokens(ctx context.Context, h tokenAPI, existing map[string]*g.AccessToken, ids []int64) error {
	for _, id := range ids {
		if err := h.remove(ctx, id); err != nil {
			return err
		}
		maps.DeleteFunc(existing, func(_ string, tok *g.AccessToken) bool { return tok.ID == id })
	}
	return nil
}

// clock is the time now, for rotation.
func (r *userSync) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// wakeAt asks for the User to be synced again at at, for a token to be
// rotated or a replaced one revoked; zero asks for nothing.
func (r *userSync) wakeAt(at time.Time) {
	if !at.IsZero() && (r.wake.IsZero() || at.Before(r.wake)) {
		r.wake = at
	}
}

// tokenStatus is the status of spec token t, created as id at created (zero
// when not known) and written to secretName.
func tokenStatus(t *hyperv1.AccessToken, id int64, secretName string, created time.Time) hyperv1.AccessTokenStatus {
	st := hyperv1.AccessTokenStatus{Name: t.Name, ID: id, SecretName: secretName,
		Scopes: slices.Clone(t.Scopes), Repositories: slices.Clone(t.Repositories)}
	if !created.IsZero() {
		st.CreatedAt = &metav1.Time{Time: created.Truncate(time.Second)}
		if t.RotateAfterHours != nil {
			st.RotatesAt = &metav1.Time{Time: st.CreatedAt.Add(time.Duration(*t.RotateAfterHours) * time.Hour)}
		}
	}
	return st
}

func (r *UserReconciler) writeTokenSecret(ctx context.Context, user *hyperv1.User, name string,
	token *g.AccessToken, t *hyperv1.AccessToken) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: user.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.CreationTimestamp.IsZero() {
			secret.Labels = labels(user.Name)
		} else if !metav1.IsControlledBy(secret, user) {
			return fmt.Errorf("secret %s exists and doesn't belong to the user", name)
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[tokenIDAnnotation] = strconv.FormatInt(token.ID, 10)
		secret.Annotations[tokenScopesAnnotation] = strings.Join(t.Scopes, ",")
		if len(t.Repositories) > 0 {
			secret.Annotations[tokenRepositoriesAnnotation] = strings.Join(t.Repositories, ",")
		} else {
			delete(secret.Annotations, tokenRepositoriesAnnotation)
		}
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{"token": []byte(token.Token), "username": []byte(user.Name)}
		return controllerutil.SetControllerReference(user, secret, r.Scheme)
	})
	return err
}

// deleteTokenSecret deletes a token Secret the User owns.
func (r *UserReconciler) deleteTokenSecret(ctx context.Context, user *hyperv1.User, name string) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: user.Namespace}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(secret, user) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, secret))
}

// revokeToken deletes every token the operator created for spec token
// st.Name, rotated ones included, and its Secret. other are the spec's
// token names, whose tokens aren't st's.
func (r *userSync) revokeToken(ctx context.Context, h tokenAPI, user *hyperv1.User, st hyperv1.AccessTokenStatus,
	existing map[string]*g.AccessToken, other map[string]bool) error {
	family := tokenFamily(existing, st.Name, other)
	ids := make([]int64, 0, len(family))
	for _, tok := range family {
		ids = append(ids, tok.ID)
	}
	if err := removeTokens(ctx, h, existing, ids); err != nil {
		return fmt.Errorf("deleting: %w", err)
	}
	return r.deleteTokenSecret(ctx, user, st.SecretName)
}

// revokeTokens deletes every token the operator created for the user, ahead
// of deleting the account: if the forge refuses the account's deletion, its
// tokens must not outlive the User.
func (r *userSync) revokeTokens(ctx context.Context, user *hyperv1.User) error {
	if len(user.Status.Tokens) == 0 {
		return nil
	}
	h, err := r.tokensFor(ctx, user)
	if err != nil {
		return err
	}
	existing, err := h.list(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, st := range user.Status.Tokens {
		if err := r.revokeToken(ctx, h, user, st, existing, nil); err != nil {
			errs = append(errs, fmt.Errorf("access token %s: %w", st.Name, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	user.Status.Tokens = nil
	return nil
}
