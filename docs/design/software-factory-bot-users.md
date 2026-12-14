# Design: bot users with scoped, rotating tokens

Status: ready for review · Phase 1 of the [software factory plan](software-factory.md)

## Summary

`User` gets three additions so an agent can have an identity of its own:

1. **`bot: true`** makes an account that nobody can sign in to. The operator never stores a password for it, and mints its tokens with the forge's admin credentials. On Gitea 28 and later the account is also given Gitea's bot type, and on Forgejo it gets `is_bot` once a release has it.
2. **`tokens[].repositories`** limits a token to named repositories, on Forgejo v15 and later. On Gitea, which can't limit a token this way, such a token is not created, and the bot's reach is narrowed by giving it access only to the repositories it should touch.
3. **`tokens[].rotateAfterHours` and `gracePeriodMinutes`** replace a token on a schedule, keeping the old one valid long enough for running jobs to finish.

Tokens still go to a Secret, and consumers get them from there. For agent jobs, `Repo.spec.actions.secrets` copies the Secret into an Actions secret and rewrites that secret on every rotation, which it already does for any referenced Secret.

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: triage-bot
spec:
  instance: {name: git}
  bot: true
  email: triage-bot@noreply.git.example.com
  tokens:
  - name: agent
    scopes: [write:repository, write:issue]
    repositories: [platform/api]   # Forgejo v15+; on Gitea: TokenRepositoriesUnsupported
    rotateAfterHours: 24
    gracePeriodMinutes: 90
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: api
spec:
  org: {name: platform}
  collaborators:
  - {user: triage-bot, permission: write}
  actions:
    secrets:
    - name: AGENT_TOKEN
      secretKeyRef: {name: triage-bot-agent-token, key: token}
```

## Background

These facts come from reading the forges' source, at Gitea v1.27.3 (the operator's default), Gitea v28.4.0, Forgejo v17.0.2 (anvil's build) and Forgejo `main` on 2026-12-06.

- **How the operator mints tokens today.** `syncTokens` signs in as the user with the password from the user's Secret (`internal/client.AsUser`), because both forges refuse token creation over token auth, Sudo included. That is why the CRD rejects tokens for a user with a `sourceId`.
- **The admin can mint tokens for another user.** `POST /users/{username}/tokens` is `reqSelfOrAdmin` plus `reqBasicOrRevProxyAuth`, and creates the token for the user in the path. This is the same on Gitea 1.27.3, Gitea 28.4.0 and Forgejo 17.0.2. A site admin signed in with its password can therefore mint any user's tokens. The operator keeps that password in the `<forge>-admin` Secret. Forgejo 16 and later also have `POST /admin/users/{username}/tokens`, which takes an admin token ([forgejo#12323](https://codeberg.org/forgejo/forgejo/pulls/12323)).
- **Gitea 28 bots.** `UserTypeBot` accounts can use tokens (`IsTokenAccessAllowed`), can't be site admins (`ErrBotCanNotBeAdmin`), must be local, and can't be impersonated. An account becomes a bot through `PATCH /admin/users/{username}` with `"type": "Bot"`, which refuses a password, `source_id` or `login_name` in the same request. Converting in the web UI clears the password hash, but converting through the API leaves it in place.
- **Forgejo bots.** Forgejo 17 keeps the `UserTypeBot` constant from the fork, but has no way to set it. Forgejo `main` (v18, unreleased) adds `is_bot` to `EditUserOption` ([forgejo#12571](https://codeberg.org/forgejo/forgejo/pulls/12571)).
- **`prohibit_login` blocks the API too.** On Forgejo, the API middleware rejects a signed-in doer with `ProhibitLogin` (`routers/api/shared/middleware.go`). A login-disabled account therefore can't use its own token. The report proposed exactly that for Forgejo bots, so that idea is dropped.
- **Repo-limited tokens.** Forgejo v15 and later accept `repositories: [{owner, name}]` in `CreateAccessTokenOption`. A repo-limited token may carry only `read:issue`, `write:issue`, `read:repository` and `write:repository`, and can't be public-only (`services/authz/access_token.go`). Gitea 28 has no repo-limited PATs. Its deploy tokens (`POST /repos/{owner}/{repo}/keys/tokens`) authenticate git over HTTPS only. They can't call the API, so they can't open a PR, and they belong to the repository rather than to the bot.
- **Token expiry.** Neither forge's token API takes an expiry. Rotation has to be the operator's job. Gitea 28's PAT regeneration ([#38907](https://github.com/go-gitea/gitea/pull/38907), `RegenerateAccessToken`) keeps the token's name and ID but replaces its value at once, so the old value stops working with no grace period. Rotation creates a new token instead.
- **Token names.** A token's name must be unique per user (`AccessTokenByNameExists`), and the column is a plain `varchar(255)`.
- **Actions secrets follow their Secrets.** Repo, Org and User list their `actions.secrets` references in `watchSecretRefs`, so a change to a referenced Secret's data rewrites the Actions secret. The reference is namespace-local.

## Goals

- An agent can act as an account that no person can sign in to, on both forges and on every version the operator supports.
- A token can be limited to named repositories wherever the forge enforces it, and is never broader than the spec asks for where the forge can't.
- Tokens rotate on a schedule without breaking a job that is using the old one.
- Existing `User`s and their tokens keep working unchanged.

## Non-goals

- **Changing how non-bot users get tokens.** Admin-minted tokens would also lift the `sourceId` rule for people's accounts. That change affects existing users, so it is tracked separately in #824.
- **Gitea deploy tokens.** They give git access without API access or the bot's identity, which is not what an agent needs. A `Repo.spec.deployTokens` field could come later for git-only consumers.
- **Secretless tokens.** Pods authenticating with a projected ServiceAccount token is [workload identity](software-factory-workload-identity.md), Phase 3.
- **Bots on a forge reached through `instance.connection` on Gitea, or Forgejo before 16.** The operator holds only an admin token for those, and the forge needs the admin's password to mint another user's token. Such a User reports `AdminPasswordRequired`. The Phase 0 spike settled on an optional admin password Secret on the connection; see the open questions.

## API

### `UserSpec`

```go
// bot makes an account for a program rather than a person. Nobody can
// sign in to it: the operator gives it a random password that it doesn't
// keep, and mints its tokens with the forge's admin account. On Gitea
// 28 and later the account also has Gitea's bot type, which can't be a
// site admin and gets no notifications. A bot can't have password,
// sourceId, loginName or admin. Changing bot on an existing account is
// refused: create a new User.
// +optional
Bot bool `json:"bot,omitempty"`
```

CEL rules on `UserSpec`:

- `!self.bot || (!has(self.password) && (!has(self.sourceId) || self.sourceId == 0) && !has(self.loginName) && !self.admin)`, with the message "a bot has no password, login source or admin rights".
- `self.bot == oldSelf.bot` as a transition rule, with the message "bot can't be changed on an existing User". This is the safest choice. Turning a person's account into a bot would leave a password that someone knows, and turning a bot into a person needs a password that nobody has.

### `AccessToken`

```go
// repositories limits the token to these repositories, each
// "owner/name". Only Forgejo v15 and later can limit a token this way;
// on Gitea the token isn't created and the User reports
// TokenRepositoriesUnsupported. A limited token can only have the
// read:issue, write:issue, read:repository and write:repository scopes.
// Changing the list replaces the token.
// +listType=set
// +kubebuilder:validation:MaxItems=64
// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
// +kubebuilder:validation:items:MaxLength=201
// +optional
Repositories []string `json:"repositories,omitempty"`

// rotateAfterHours replaces the token with a new one once it is this
// old. The Secret is updated in place and the old token stays valid for
// gracePeriodMinutes more. Unset never rotates.
// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:Maximum=8760
// +optional
RotateAfterHours *int32 `json:"rotateAfterHours,omitempty"`

// gracePeriodMinutes is how long a replaced token stays valid, so that
// jobs and pods holding it can finish. It applies when the token is
// rotated or its scopes or repositories change, but not when its Secret
// is deleted, which revokes the token at once. Defaults to 60. Set it
// longer than the longest job that uses the token.
// +kubebuilder:validation:Minimum=0
// +kubebuilder:validation:Maximum=10080
// +optional
GracePeriodMinutes *int32 `json:"gracePeriodMinutes,omitempty"`
```

CEL rules on `AccessToken`:

- `!has(self.repositories) || self.scopes.all(s, s in ['read:issue', 'write:issue', 'read:repository', 'write:repository'])`, with the message "a token limited to repositories can only have issue and repository scopes". This copies Forgejo's own rule, so the mistake shows up at `kubectl apply` rather than as a forge error.
- `!has(self.rotateAfterHours) || !has(self.gracePeriodMinutes) || self.gracePeriodMinutes < self.rotateAfterHours * 60`, with the message "gracePeriodMinutes must be shorter than rotateAfterHours".

The integer-unit fields follow the repo's existing style (`timeoutMinutes`, `pollIntervalSeconds`) and kube-api-linter's rule against durations.

### `AccessTokenStatus`

```go
// createdAt is when the token in the Secret was created.
// +optional
CreatedAt *metav1.Time `json:"createdAt,omitempty"`

// rotatesAt is when the token will next be replaced, for tokens with
// rotateAfterHours.
// +optional
RotatesAt *metav1.Time `json:"rotatesAt,omitempty"`

// repositories the token was created for.
// +listType=atomic
// +kubebuilder:validation:MaxItems=64
// +optional
Repositories []string `json:"repositories,omitempty"`
```

### Conditions

`Ready` is False with one of these reasons. Each case is a missing capability rather than a failure, so the controller doesn't retry it on a backoff. It waits for a spec or Forge change.

| Reason | When |
|---|---|
| `TokenRepositoriesUnsupported` | A token has `repositories` and the forge is Gitea, or Forgejo older than v15. That token isn't created; the others are. |
| `AdminPasswordRequired` | `bot` on a Gitea, or Forgejo older than v16, reached through `instance.connection` without `adminPasswordSecretRef`, or whose token's account isn't a site admin. |

## Design

### Creating a bot

1. Create the account with `POST /admin/users`, with `must_change_password: false`, `send_notify: false` and a random 32-byte password. The password is never written anywhere, so nobody, including the operator, can sign in with it.
2. On Gitea 28 and later, `PATCH /admin/users/{name}` with `{"type": "Bot"}` and no auth fields. On Forgejo with `is_bot`, `PATCH` with `{"is_bot": true}`. Both are detected through the forge capability set (see [the plan](software-factory.md#cross-cutting-decisions)), not by hard-coded version checks in the User controller.
3. The bot type is checked on every reconcile, as the other account fields are now, so a type changed in the web UI is set back.

No password Secret is created for a bot. `passwordRef` and `password()` are not called for one.

The API conversion leaves the random password's hash in place, unlike the web UI's. That's acceptable because nobody knows the password. Clearing it would need anvil, for no gain in security.

**Email.** A forge with mail configured lets anyone who can read a user's mail reset its password. Gitea 28's bot type has no password reset, but older Gitea and current Forgejo do. A bot's `email` must therefore be an address nobody receives mail at, such as one under the forge's `NO_REPLY_ADDRESS` domain or a made-up domain. With such an address, a reset link goes nowhere, so anvil doesn't need to clear the password. The field's doc comment and the docs say so. The CRD doesn't enforce it, because the operator can't tell which addresses are delivered.

### Minting a bot's tokens

`syncTokens` takes a minting client instead of always calling `asUser`:

| Forge | Client | Endpoint |
|---|---|---|
| Forgejo v16+ | The admin token the operator already uses | `/admin/users/{bot}/tokens` |
| Gitea, Forgejo < v16, managed by the operator | Basic auth as the admin, from `<forge>-admin` (`username`, `password`) | `/users/{bot}/tokens` |
| Gitea, Forgejo < v16, through `instance.connection` with `adminPasswordSecretRef` | Basic auth as the admin the connection's token belongs to, with the password from that Secret | `/users/{bot}/tokens` |
| Gitea, Forgejo < v16, through `instance.connection` without it | None | `AdminPasswordRequired` |

The Gitea SDK's `CreateAccessToken`, `ListAccessTokens` and `DeleteAccessToken` act on the signed-in user, so `internal/client` gets three small helpers that take the target username. The SDK doesn't have `repositories` either, so the create helper sends its own `CreateAccessTokenOption` with the field. The rest of `syncToken` stays the same: it compares the Secret's annotations, replaces a token whose scopes changed, and cleans up a created token whose Secret write failed.

Non-bot users keep signing in as themselves. Moving them onto the same path is #824.

### Repository limits

- **Forgejo v15+:** `repositories` is sent as `[{owner, name}]`. It is recorded in a new Secret annotation, `hyperspike.io/token-repositories`, next to the scopes, and a change replaces the token, as a scope change does now.
- **Gitea, and Forgejo < v15:** the token isn't created. If it already exists, because `repositories` was added to an existing token, the existing token is revoked and its Secret deleted. Keeping a broader token than the spec allows would be failing open. The other tokens on the User are still synced, and `Ready` is False with `TokenRepositoriesUnsupported`, naming the token.

> **Bots that run agents get read access, not write.** The Phase 0 spike ([#857](https://github.com/hyperspike/forge-operator/issues/857)) showed that a bot with write access can run its code on any runner serving the repository, with its secrets, on both forges. Such bots work from forks, and `bot: true` also makes the account a restricted user, which `User` can't do today. The examples here that give a bot write access are for bots that don't run untrusted code. See [keeping the agent in its sandbox](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).

**Narrowing a bot on Gitea.** A Gitea PAT reaches every repository its account can reach. A bot's account starts out with access to none, so it is narrowed by giving it access only where it needs it: as a collaborator on `Repo.spec.collaborators`, or as a member of a team without `includeAllRepos`. The docs should present this as the Gitea way to do it, and warn against adding a bot to an org's Owners team.

### Rotation

A rotating token's forge name is `<name>-<unix seconds at creation>`, such as `agent-1796572800`. A token without `rotateAfterHours` keeps the plain `<name>`, so existing tokens are unaffected. The timestamp in the name is the source of truth for rotation. It survives a lost status write, and the controller can find every token belonging to a spec token by its `<name>-` prefix, so a token left mid-rotation is never forgotten.

On each reconcile, for a rotating token:

1. **Current token.** The current token is the one whose ID is in the Secret's `hyperspike.io/token-id` annotation. If it is at least `rotateAfterHours` old, by the timestamp in its name, or its scopes or repositories changed, the controller creates `<name>-<now>`, writes it to the Secret in place (data and annotations, in one update), and only then treats the old one as retiring. If the Secret write fails, the new token is deleted, as now, and the old one stays current.
2. **Retiring tokens.** Any other token named `<name>-<t>` is revoked once the current token is at least `gracePeriodMinutes` old. The grace period is measured from when the old token was replaced, which is the current token's creation time, not from the old token's own age.
3. **Deleted Secret.** If the Secret is gone, every `<name>-*` token is revoked straight away and a new one is created, as a deleted Secret does now. A deleted Secret is how someone says a token leaked, so there is no grace period.
4. **Next wake-up.** The controller returns `RequeueAfter` set to the earlier of the next rotation and the next revocation. Rotation is driven by time, with nothing to watch, so this is the case the polling convention allows.

`status.tokens[]` gains `createdAt` and `rotatesAt`, which are informational only.

**Consumers.** A Secret update reaches each kind of consumer differently:

- **Actions secrets.** A referenced Secret's new data triggers the Repo, Org or User controller, which writes the new value. Jobs that started earlier still hold the old token, and the grace period covers them.
- **Pods using the Secret through `env`** keep the old value until they restart. **Mounted volumes** pick up the change within the kubelet's sync period. The docs should say to pick `gracePeriodMinutes` with this in mind, or restart consumers on a hash annotation.

### Deleting a bot

The same as any User: its tokens are revoked first, then the account is deleted. The revocation uses the minting client and covers every `<name>-*` token.

## Testing

- **envtest (`internal/controller`).** The CEL rules: bot with password, sourceId, loginName or admin; flipping `bot`; repository-limited scopes; grace period against rotation. Status and conditions for `TokenRepositoriesUnsupported` and `AdminPasswordRequired`, using a fake forge client.
- **Unit.** Rotation planning as a pure function: given the time, the tokens in the forge (names and IDs) and the Secret's annotations, it returns what to create and what to revoke, and the requeue time. Cover a lost status write, a failed Secret write, a deleted Secret and a scope change in the middle of a grace period.
- **Integration (`test/integration`, Gitea and Forgejo containers).**
  - A bot on Gitea 1.27 and 28 and on Forgejo 17: the account exists, can't sign in with any password the test knows, and its token works. On Gitea 28, `type` is `Bot`.
  - A repo-limited token on Forgejo can read the named repository and gets 404 on another. On Gitea, the same spec creates no token.
  - Rotation with `rotateAfterHours: 1`, driven by an injected clock: after rotation both tokens work, and after the grace period only the new one does.
  - A Repo's Actions secret changes when the token rotates. Actions secret values can't be read back, so check the Repo controller's write through its status `source`.

## Rollout

1. **Capability set.** Version and forge detection that controllers share, starting with `botType`, `repoLimitedTokens` and `adminTokenAPI`.
2. **Bot accounts.** `bot`, admin-minted tokens and the CEL rules.
3. **Repository limits.** `repositories` and `TokenRepositoriesUnsupported`.
4. **Rotation.** `rotateAfterHours`, `gracePeriodMinutes` and the status fields.
5. **Docs.** A "Bots" section in `docs/resources/users.md`, and the first part of `docs/gitea/agents.md`.
6. **Unmanaged Gitea.** `adminPasswordSecretRef` on `GiteaConnection`, from the open questions, with `docs/resources/external.md` and the bot section of `docs/resources/users.md`.

Steps 2 to 4 and 6 each regenerate the CRDs, the chart and `docs/reference/api.md`.

## Open questions

- **Bots on unmanaged Gitea (settled by the Phase 0 spike, [#857](https://github.com/hyperspike/forge-operator/issues/857)): an optional admin password Secret on `GiteaConnection`.** On 2026-12-13, against Gitea 1.27.3 and 28.4.0 (sqlite, rootless):

  | Way to mint a token for `botty` | 1.27.3 | 28.4.0 |
  |---|---|---|
  | Admin token, `POST /users/botty/tokens`, with or without `Sudo: botty` | 401 "auth required" | 401 |
  | Admin token, `POST /admin/users/botty/tokens` | 404, no such route | 404 |
  | Admin basic auth, `POST /users/botty/tokens`, with or without `Sudo: botty` | 201 | 201, also once `botty` is `type: Bot` |
  | Admin token sets the bot's password, the bot mints over basic auth | 201 | 201 for a user. A `Bot` can't have a password set (400 "a bot account cannot have a password or authentication source"). Going Bot → User → set password → mint → Bot works, and the token outlives the conversion back. |
  | Reverse-proxy auth (`ENABLE_REVERSE_PROXY_AUTHENTICATION_API`), `X-WEBAUTH-USER: botty` | not tried | 403 for a `Bot`. The same header as `root` creates users, so anyone who can reach Gitea past the proxy is the admin. |

  Only the admin's password works on both releases without weakening the bot or the forge. `GiteaConnection` gets an optional `adminPasswordSecretRef`. When it's set, a bot's tokens are minted over basic auth as the admin that `GET /user` names with the connection's token, with the same request the operator already sends to a Gitea it deploys (no `Sudo`). If that account isn't a site admin, the User reports it rather than trying. Without the field, the User reports `AdminPasswordRequired`, as now. The Secret joins `connectionSecretRefs`, so a changed password applies straight away, as the token does. Forgejo before 16 has the same gap and the same admin basic auth, so the field covers it too; the spike didn't try it. The password route is rejected: it gives the bot a usable password, and on Gitea 28 it turns the bot into a user while each token is minted, every rotation. Reverse-proxy auth is rejected because it needs the forge's config changed, and it trusts a header that anything reaching Gitea can send.

  Basic auth limits which admin can be used. Gitea refuses it for an account with security keys enrolled, and asks an account with TOTP for a one-time code (`X-Gitea-OTP`) the operator can't give. An account that signs in only through OAuth2 has no password. The docs should say to give the operator its own local admin account without 2FA, and make the connection's token one of its tokens.
- **Gitea 28 bot and basic auth (settled by the Phase 0 spike, [#857](https://github.com/hyperspike/forge-operator/issues/857)).** On Gitea 28.4.0, an account converted to `type: Bot` through `PATCH /admin/users/{name}` keeps its password hash, but Gitea refuses that password everywhere. Basic auth on the API answers 401, including for `POST /users/{name}/tokens` as the bot, and web sign-in fails with "Username or password is incorrect". The same password worked over basic auth before the conversion. Tokens the admin mints, signed in with its own password, work. A bot's password can't be used even by someone who knows it, so anvil doesn't need to clear the hash on Gitea 28.
