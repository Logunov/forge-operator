# External instances

`User`, `Org`, `Repo`, `MigrateRepo`, `Runner` and `OAuthApp` can manage a Gitea or
Forgejo the operator doesn't deploy, such as one outside the cluster or
installed some other way. In place of a `Forge` by name, their `instance`
holds a `connection`: the forge's URL and a Secret with a site
administrator's access token.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: corp-git-admin
  namespace: platform
stringData:
  token: <access token>
---
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: platform
  namespace: platform
spec:
  instance:
    connection:
      url: https://git.example.com
      tokenSecretRef:
        name: corp-git-admin
        key: token
      # caSecretRef:              # only for a privately signed certificate
      #   name: corp-git-ca
      #   key: ca.crt
      # adminPasswordSecretRef:   # only for bot Users on Gitea or Forgejo before 16
      #   name: corp-git-admin
      #   key: password
```

A `Repo` takes its instance from its owner, so a repository in this org
needs nothing more. A `Runner` takes a connection in `spec.instance` to
register instance-wide; a `Runner` with `spec.org` uses the org's.

- **Secrets** are read from the namespace of the resource holding the
  connection. Each resource that connects needs its own copy, or put them
  in one namespace.
- **The token** needs only what the resources using it do; see
  [What the token needs](#what-the-token-needs). A site administrator's
  token with `all` covers everything. The token Secret is watched, so
  rotating the token in place applies at once.
- **Reachability.** The operator must reach the URL. A `Runner`'s pods
  register at the same URL, so it must work from them too. While the forge
  can't be reached, or the CA Secret is missing, `Ready` is False with the
  error and the operator retries with backoff.
- **Deleting the token Secret** counts as the forge going away, as deleting
  a `Forge` does: `Ready` is False with `GiteaNotFound` until the Secret is
  back, and a resource deleted meanwhile is released without removing what
  it made in the forge. That keeps a namespace being deleted, which takes
  the Secret with it, from being held by the resources' finalizers.
- **Bots** (`User` with `bot: true`) need `adminPasswordSecretRef` on a
  Gitea, or a Forgejo before 16. Those forges mint another user's tokens
  only for an admin signed in with a password, so the operator signs in as
  the account the token belongs to, with this password. Use a local admin
  account kept for the operator, without two-factor authentication or
  security keys, which Gitea refuses basic auth for, and make the token one
  of its tokens. Without the field, or if the token's account isn't a site
  admin, the bot's tokens aren't created and `Ready` is False with
  `AdminPasswordRequired`. Forgejo 16 and later mints them with the token,
  and doesn't read the password. The Secret is watched, as the token's is.

## What the token needs

Each resource reads its own connection's token, so an org's resources can
run on an org owner's token in their namespace while `User`s use a site
administrator's in another.

| Resource | Account | Scopes |
|---|---|---|
| `Org`, and `Repo`, `MigrateRepo` and `Runner` (with `spec.org`) in it | an owner of the org, or for an org that doesn't exist yet, a user allowed to create orgs (who becomes its owner) | `write:organization`, `write:repository` |
| `Repo` or `MigrateRepo` owned by a `User` | site administrator | `write:admin`, `write:repository` |
| `User` | site administrator | `write:admin`, `write:user`, plus `write:organization` to leave orgs when it is deleted |
| `Runner` with `spec.instance` (instance-wide) | site administrator | `write:admin` |
| `OAuthApp` | the user the application belongs to | `write:user` |

An org owner's token can't manage `User`s or instance-wide `Runner`s.
Before it creates anything, the operator checks that such a resource's
token may use the forge's admin API, and if not sets `Ready` False with
`AdminTokenRequired`, rather than failing halfway with the forge's 403. A
`User` stopped there never created an account, so deleting it releases it
at once. Point these at a site administrator's token, and don't reuse the
org's connection for them. The check runs on each reconcile, and again
hourly, since the token's account being made an admin isn't something the
operator can watch.

## What isn't available

Features that run inside the forge's pod, through the operator's anvil
sidecar, need a `Forge` the operator deploys, and the API rejects a
connection for them:

- `Auth` login sources.
- `Backup`s.

An `Org` without `spec.website` doesn't default it from the instance's
ingress host, since there is no `Forge` resource to read it from.

## Runners without an API token

A `Runner` with a connection holds an API token in its namespace: a site
administrator's for an instance-wide `Runner`, or an org owner's for one
with `spec.org`. To run runners for a forge in another cluster without one,
use
[`spec.remote`](runners.md#remote-runners) and a registration token
instead.
