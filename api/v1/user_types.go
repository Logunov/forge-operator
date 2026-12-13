/*
Copyright 2024.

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

package v1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// UserSpec is the desired state of a forge account.
// +kubebuilder:validation:XValidation:rule="!has(self.tokens) || size(self.tokens) == 0 || !has(self.sourceId) || self.sourceId == 0",message="tokens need the forge's own password, which a user with a sourceId doesn't sign in with"
// +kubebuilder:validation:XValidation:rule="!has(self.bot) || !self.bot || ((!has(self.password) || ((!has(self.password.name) || size(self.password.name) == 0) && size(self.password.key) == 0)) && (!has(self.sourceId) || self.sourceId == 0) && (!has(self.loginName) || size(self.loginName) == 0) && (!has(self.admin) || !self.admin))",message="a bot has no password, login source or admin rights"
// +kubebuilder:validation:XValidation:rule="(has(self.bot) && self.bot) == (has(oldSelf.bot) && oldSelf.bot)",message="bot can't be changed on an existing User"
type UserSpec struct {
	// bot makes an account for a program, such as an agent, rather than a
	// person. Nobody can sign in to it: the operator gives it a random
	// password that it doesn't keep, and mints its tokens with the forge's
	// admin account. The account is a restricted user, which sees only the
	// orgs, teams and repositories it is given, and whose PRs from forks
	// always wait for approval before their workflows run. On Gitea 28 and
	// later it also has Gitea's bot type. A bot can't have password,
	// sourceId, loginName or admin, and its email should be an address
	// nobody receives mail at, since a forge with mail configured lets
	// whoever reads it reset the password. Changing bot on an existing User
	// is refused: create a new User.
	// +optional
	Bot bool `json:"bot,omitempty"`

	// email is the user's email address.
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=254
	// +kubebuilder:validation:Pattern=`^[^@\s]+@[^@\s]+$`
	// +required
	Email string `json:"email"`

	// fullName is the user's display name.
	// +kubebuilder:validation:MaxLength=100
	// +optional
	FullName string `json:"fullName,omitempty"`

	// sendNotify emails the user when the account is created.
	// +kubebuilder:default:=false
	// +optional
	SendNotify bool `json:"sendNotify,omitempty"`

	// sourceId is the ID of the login source the user signs in with, when
	// not the forge's own passwords.
	// +kubebuilder:validation:Minimum=0
	// +optional
	SourceId int64 `json:"sourceId,omitempty"`

	// loginName is the user's name at the login source. Defaults to
	// metadata.name.
	// +kubebuilder:validation:MaxLength=255
	// +optional
	LoginName string `json:"loginName,omitempty"`

	// visibility is not read.
	// +optional
	Visibility string `json:"visibility,omitempty"`

	// admin makes the user a site administrator.
	// +optional
	Admin bool `json:"admin,omitempty"`

	// password is the Secret key holding the user's password, read when the
	// account is created. If the Secret doesn't exist the operator creates it
	// with a random password. The name defaults to "<user>-password" and the
	// key to "password".
	// +optional
	Password corev1.SecretKeySelector `json:"password,omitempty"`

	// sshkeys are public SSH keys added to the account. Keys the operator
	// added are removed once the list drops them; keys the user added in the
	// forge are left alone.
	// +listType=atomic
	// +optional
	SSHkeys []string `json:"sshkeys,omitempty"`

	// actions sets the user's Actions secrets and variables, which the
	// user's own repositories can use.
	// +optional
	Actions *ActionsSpec `json:"actions,omitempty"`

	// tokens are access tokens for the user, each written to a Secret. The
	// forge only creates a token for the user signing in with its password,
	// so a user with a sourceId can't have tokens. A bot's tokens are
	// minted with the forge's admin account instead. Each token needs a
	// Secret of its own.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.secretName) || self.filter(u, has(u.secretName) && u.secretName == t.secretName).size() == 1)",message="tokens must not share a secretName"
	// +optional
	Tokens []AccessToken `json:"tokens,omitempty"`

	// instance is the Gitea to create the user in.
	// +required
	// +kubebuilder:validation:XValidation:rule="has(self.connection) || has(self.name)",message="set name or connection"
	Instance InstanceType `json:"instance"`
}

// AccessToken is a forge access token for a user, written to a Secret.
// +kubebuilder:validation:XValidation:rule="!has(self.rotateAfterHours) || !has(self.gracePeriodMinutes) || self.gracePeriodMinutes < self.rotateAfterHours * 60",message="gracePeriodMinutes must be shorter than rotateAfterHours"
// +kubebuilder:validation:XValidation:rule="!has(self.repositories) || size(self.repositories) == 0 || self.scopes.all(s, s in ['read:issue', 'write:issue', 'read:repository', 'write:repository'])",message="a token limited to repositories can only have issue and repository scopes"
type AccessToken struct {
	// name of the token in the forge, unique for the user.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// scopes of the token, such as write:repository, read:package or all.
	// A token's scopes can't be edited, so changing them replaces the
	// token.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:Pattern=`^(all|(read|write):[a-z_]+)$`
	// +required
	Scopes []string `json:"scopes"`

	// secretName is the Secret the token is written to, under the key
	// "token", with the username under "username". The Secret belongs to
	// the User. Defaults to "<user>-<name>-token". Deleting the Secret
	// replaces the token with a new one.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// repositories limits the token to these repositories, each
	// "owner/name": it can't reach private repositories outside the list,
	// and can only read public ones. Only Forgejo v15 and later can limit
	// a token this way:
	// on Gitea, or older Forgejo, the token isn't created, one created
	// before is revoked, and the User reports TokenRepositoriesUnsupported.
	// A limited token can only have the read:issue, write:issue,
	// read:repository and write:repository scopes. Changing the list
	// replaces the token.
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=201
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
	// +optional
	Repositories []string `json:"repositories,omitempty"`

	// rotateAfterHours replaces the token with a new one once it is this
	// old. The Secret is updated in place, and the old token stays valid
	// for gracePeriodMinutes more. The token's name in the forge gets the
	// Unix time it was created as a suffix, such as agent-1796572800.
	// Unset never rotates.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8760
	// +optional
	RotateAfterHours *int32 `json:"rotateAfterHours,omitempty"`

	// gracePeriodMinutes is how long a replaced token stays valid, so that
	// jobs and pods holding it can finish: set it longer than the longest
	// job that uses the token. It applies when the token is rotated or its
	// scopes or repositories change, but not when its Secret is deleted,
	// which revokes the token at once. Defaults to 60 with
	// rotateAfterHours; without either, a replaced token is revoked at
	// once. Like rotateAfterHours, it gives the token's name in the forge
	// a time suffix.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +optional
	GracePeriodMinutes *int32 `json:"gracePeriodMinutes,omitempty"`
}

// AccessTokenStatus is an access token the operator created.
type AccessTokenStatus struct {
	// name of the token in the forge.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`

	// id of the token in the forge.
	// +optional
	ID int64 `json:"id,omitempty"`

	// secretName is the Secret the token was written to.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// scopes the token was created with.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	Scopes []string `json:"scopes,omitempty"`

	// repositories the token is limited to, if any.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=201
	// +optional
	Repositories []string `json:"repositories,omitempty"`

	// createdAt is when the token in the Secret was created, where the
	// operator knows it.
	// +optional
	CreatedAt *metav1.Time `json:"createdAt,omitempty"`

	// rotatesAt is when the token will next be replaced, for tokens with
	// rotateAfterHours.
	// +optional
	RotatesAt *metav1.Time `json:"rotatesAt,omitempty"`
}

// UserStatus is the observed state of a User.
type UserStatus struct {
	// observedGeneration is the metadata.generation the controller last
	// reconciled; the conditions describe that spec. It is behind
	// metadata.generation while a spec change hasn't been reconciled yet.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// provisioned is true once the user exists in the forge.
	// It is deprecated in favour of the Ready condition: it is still set,
	// and will be removed in a later release.
	// +optional
	Provisioned bool `json:"provisioned,omitempty"`

	// actions records the Actions secrets and variables the operator
	// created.
	// +optional
	Actions *ActionsStatus `json:"actions,omitempty"`

	// tokens are the access tokens the operator created.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Tokens []AccessTokenStatus `json:"tokens,omitempty"`

	// conditions report the user's state. "Ready" is True once the account exists in the forge and matches the spec,
	// and False, with a reason, while it waits for its Gitea instance or
	// the last attempt failed.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// User is an account in a Gitea instance, named after the User. Deleting it
// deletes the account.
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type="string",priority=1,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type User struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the User.
	// +optional
	Spec UserSpec `json:"spec,omitempty"`
	// status is the observed state of the User.
	// +optional
	Status UserStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// UserList is a list of Users.
type UserList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of Users.
	// +required
	Items []User `json:"items"`
}
