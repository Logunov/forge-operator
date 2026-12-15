# Users and access tokens

A `User` is an account in a `Forge` instance. Its username is the `User`'s
`metadata.name`.

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: alice
spec:
  instance:
    name: gitea              # namespace defaults to the User's
  email: alice@example.com
  fullName: Alice Example
  admin: false
  password:                  # defaults to Secret alice-password, key password
    name: user-passwords
    key: alice
  sshkeys:
  - ssh-ed25519 AAAAC3Nza... alice@laptop
```

## What the operator keeps in sync

| Field | Behaviour |
|-------|-----------|
| `email`, `fullName`, `admin` | Kept matching the spec; edits in the web UI are reverted. |
| active | Always on: an account the operator manages can always sign in. |
| `password` | Read **once**, when the account is created. If the Secret doesn't exist, the operator creates it with a random password. Later changes to either side aren't synced. |
| `sshkeys` | Added to the account. Keys the operator added are removed when the list drops them; keys the user adds in the web UI are left alone. |
| `sendNotify` | Emails the user when the account is created (needs [mail](../gitea/configuration.md#mail)). |

`visibility` isn't read.

## Signing in through a login source

```yaml
spec:
  sourceId: 2         # the login source's ID, e.g. an Auth's status.sourceID
  loginName: alice@corp.example.com
```

`sourceId` creates the account bound to a login source, such as an
[`Auth`](auth.md), instead of the forge's own passwords. `loginName` is the
user's name at the source, defaulting to `metadata.name`. Accounts that
people create by signing in through SSO don't need a `User` at all; use one
when you want the account to exist (and be in teams) before their first
sign-in.

## Access tokens

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: ci-bot
spec:
  instance:
    name: gitea
  email: ci-bot@example.com
  tokens:
  - name: ci
    scopes: [write:repository, read:package]
    # secretName: ci-bot-ci-token    # the default, <user>-<token>-token
  - name: renovate
    scopes: [write:repository, write:issue]
    secretName: renovate-gitea
```

Each token is written once to its own Secret, owned by the `User`, under
`token`, with the username under `username`:

```sh
kubectl get secret ci-bot-ci-token -o jsonpath='{.data.token}' | base64 -d
```

- Scopes are `all`, or `read:` / `write:` followed by `activitypub`,
  `admin`, `issue`, `misc`, `notification`, `organization`, `package`,
  `repository` or `user`, as your forge version offers them.
- Deleting the Secret, or changing the token's scopes, replaces the token
  and revokes the old one at once: revoke a token that leaked by deleting
  its Secret. To replace tokens on a schedule, see
  [rotation](#rotating-a-token).
- Dropping a token from the list, or deleting the `User`, revokes it.
- The forge only creates tokens for a user signing in with its own
  password, so the operator signs in with the password from
  `spec.password`. Tokens fail if that password was changed in the forge,
  and a `User` with a `sourceId` can't have tokens. A [bot](#bots)'s
  tokens are minted by the forge's admin instead.

### Rotating a token

`rotateAfterHours` replaces a token with a new one once it is that old,
and `gracePeriodMinutes` keeps the token it replaced valid for a while
longer, so that jobs and pods holding it can finish:

```yaml
  tokens:
  - name: agent
    scopes: [write:repository, write:issue]
    rotateAfterHours: 24
    gracePeriodMinutes: 90   # defaults to 60 with rotateAfterHours
```

- The new token is written to the same Secret, in place. The old one is
  revoked `gracePeriodMinutes` after it was replaced.
- The grace period also applies when the token's scopes or repositories
  change. `gracePeriodMinutes` on its own, without `rotateAfterHours`,
  gives that grace period to a token that doesn't rotate.
- Deleting the Secret still revokes every token at once, with no grace
  period, since that is how you say a token leaked.
- These tokens' names in the forge end in the Unix time they were created,
  such as `agent-1796572800`, so that a new token can exist beside the one
  it replaces. Turning rotation on replaces a token created before.
- `status.tokens[]` shows `createdAt` and `rotatesAt`.

Pick `gracePeriodMinutes` for how the token is used:

- **Actions secrets** that reference the Secret (`actions.secrets` on a
  [Repo, Org or User](actions.md)) are rewritten as soon as it changes.
  Jobs that started before hold the old token, so set the grace period
  longer than your longest job.
- **Mounted Secrets** pick up the new token within the kubelet's sync
  period, about a minute.
- **Environment variables** keep the old token until the pod restarts.
  Restart those pods within the grace period, or roll them on a hash of
  the Secret.

### Limiting a token to repositories

On Forgejo 15 and later, `repositories` limits a token to the
repositories it names:

```yaml
  tokens:
  - name: agent
    scopes: [write:repository, write:issue]
    repositories: [platform/api, platform/web]
```

- The token can then only have the `read:issue`, `write:issue`,
  `read:repository` and `write:repository` scopes, as Forgejo requires.
- It can't reach private repositories outside the list, or any
  repository of a private or limited org or user. It keeps read access
  to every other public repository, and with `write:issue` read access
  is enough to open issues and comment on them. Keep the repositories a
  bot mustn't post to private, or in a private or limited org.
- Changing the list replaces the token.
- Gitea, and Forgejo before 15, can't limit a token this way. There the
  token isn't created, a token of that name made before `repositories`
  was added is revoked with its Secret, and `Ready` is False with
  `TokenRepositoriesUnsupported`, naming the token. The User's other
  tokens are still created. On Gitea, narrow what a [bot](#bots) can
  reach by what it is given access to instead.

## Bots

`bot: true` makes an account for a program, such as an AI agent or a CI
job, rather than a person:

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: triage-bot
spec:
  instance:
    name: gitea
  bot: true
  email: triage-bot@noreply.git.example.com
  tokens:
  - name: agent
    scopes: [write:repository, write:issue]
```

- **Nobody can sign in to it.** The account is created with a random
  password that the operator doesn't keep, and no password Secret is
  written. A bot can't have `password`, `sourceId`, `loginName` or
  `admin`.
- **Its tokens are minted by the admin.** On Forgejo 16 and later the
  operator uses the admin token. On Gitea, and older Forgejo, it signs in
  as the admin with the password in the `<forge>-admin` Secret, and
  creates the tokens as soon as that Secret has one. A Gitea, or a
  Forgejo before 16, reached through [`instance.connection`](external.md)
  has no such Secret: the operator signs in as the admin the connection's
  token belongs to, with the password from the connection's
  `adminPasswordSecretRef`. Without it, a bot's tokens aren't created
  there, and `Ready` is False with `AdminPasswordRequired`. The User asks
  the forge again every hour, so its tokens are created without an edit if
  the forge is later upgraded to a release that can mint them.
- **It's a restricted user.** It sees only the orgs, teams and
  repositories it is given, even public ones. Give it access to each
  repository it needs, as a collaborator or through a team without
  "all repositories", and never through an org's Owners team. On Gitea,
  where a token can't be [limited to repositories](#limiting-a-token-to-repositories),
  this is what narrows its tokens. Both forges
  also always ask for approval before running the workflows of a
  restricted user's pull requests from a fork, however many have been
  merged.
- **It has the forge's bot type** on Gitea 28 and later, which can't be
  a site admin. Forgejo gets one in a later release, and the operator
  sets it there once the forge has it.
- **Give it an email address nobody receives mail at,** such as one under
  your forge's `NO_REPLY_ADDRESS` domain. On a forge with mail
  configured, whoever reads the account's mail can reset its password.
- **It only manages an account it created.** If the forge already has an
  account with the bot's name, the operator leaves it alone, since
  whoever could sign in to it, through its password, tokens or a login
  source, still could. `Ready` is False with `AccountExists` until you
  delete the account in the forge or give the bot another name, and
  deleting the `User` doesn't delete the account. The operator records
  the account it created in the `hyperspike.io/bot-account-id`
  annotation.
- `bot` can't be changed on an existing `User`. Create a new one instead.

A bot that runs code someone else can steer, such as an agent reading
issues, shouldn't have write access to the repositories it works on.
Anything it pushes can run on any runner that serves the repository, with
the repository's secrets. Have it work from a fork, with read access to
the repository, so its pull requests wait for approval.
[AI agents](../gitea/agents.md) sets one up end to end, and the
[software factory design](../design/software-factory-agent.md#security-keeping-the-agent-in-its-sandbox)
has the details.

## Actions secrets and variables

`spec.actions` sets secrets and variables for the user's own repositories;
see [Actions secrets and variables](actions.md).

## Deleting

Deleting a `User` deletes the account, except a bot's account it didn't
create. The forge refuses while the user
owns repositories, or is the last owner of an org; the operator first
removes the user from its orgs, and on a refusal keeps the `User` with a
`DeleteRefused` Warning event until you resolve it (transfer or delete the
repositories). If the `Forge` itself is gone, the `User` is released
without calling it.

## Status

`Ready` is True once the account exists and matches the spec. While it's
False the reason says why: `GiteaNotFound`, `GiteaNotReady` (the instance
is starting), `AdminPasswordRequired` (a bot's tokens on a Gitea, or a
Forgejo before 16, reached through a connection without
`adminPasswordSecretRef`, or whose token isn't a site admin's; if another error happens
too, its message is added), `AccountExists` (a bot's name is taken by an
account it didn't create), `AdminTokenRequired` (the `User` is on a
connection whose token can't use the admin API: it isn't a site
administrator's with `write:admin`, such as an org owner's; nothing is
sent to the forge, and a `User` that never created its account is
released when deleted), `TokenRepositoriesUnsupported` (a token has
`repositories`, which the forge can't do), or `SyncFailed` with the forge's error. `status.tokens` lists
the tokens the operator created and where they were written.
