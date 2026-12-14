# Security

## Rootless pods

```yaml
spec:
  rootless: true
```

`rootless` runs Gitea from the rootless variant of its image (`spec.image`
with a `-rootless` tag suffix) and runs every container, including anvil and
the init containers, as UID 1000 with no added capabilities, no privilege
escalation, a `RuntimeDefault` seccomp profile and a read-only root
filesystem. The pod meets the `restricted`
[Pod Security Standard](https://kubernetes.io/docs/concepts/security/pod-security-standards/),
so the namespace can enforce it:

```sh
kubectl label namespace git pod-security.kubernetes.io/enforce=restricted
```

The data volume is owned by UID 1000 either way, so `rootless` can be
turned on and off on an existing instance; it rolls the pod.

[Runners](../resources/runners.md) run jobs in Docker, which needs
privileges even with their own `rootless`; keep them in a namespace of
their own that allows that.

## NetworkPolicies

```yaml
spec:
  networkPolicy:
    enabled: true
    ingressFrom:                        # the ingress controller or Gateway proxies
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ingress-nginx
    clientsFrom:                        # other in-cluster clients, e.g. CI
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: argocd
    # operatorsFrom: the Postgres and Valkey operators (defaulted)
    # metricsFrom:   Prometheus (defaults to every namespace, metrics ports only)
```

The operator creates NetworkPolicies `<name>`, `<name>-db` and
`<name>-valkey` that restrict **ingress** only; Gitea keeps its egress for
mirrors, migrations and webhooks. They need a CNI that enforces them.

| Port | Accepts |
|------|---------|
| Gitea HTTP | `ingressFrom`, runners (see below), Woodpecker servers (see below), the operator's namespace, `clientsFrom` |
| Gitea SSH | runners and `clientsFrom`; plus `ingressFrom` with `gateway.ssh`, or everyone with `externalSSH` |
| Postgres, Valkey | Gitea, their own cluster's pods, `operatorsFrom`; Postgres also Woodpecker servers |
| Metrics (with `prometheus`) | `metricsFrom` |

Runners are the runner and job pods of the `Runner`s that register with
this Gitea, directly or through an `Org`: pods labelled
`hyperspike.io/role: runner`, `hyperspike.io/instance: <gitea>` and
`hyperspike.io/instance-namespace: <its namespace>`, in a namespace that
holds such a `Runner`. Woodpecker servers are admitted the same way, with
`hyperspike.io/role: woodpecker`, from the namespaces of the `Woodpecker`s
that build this Gitea. The namespaces follow the `Runner`s and
`Woodpecker`s as they are created and deleted. With no such `Runner`, no
runner is admitted, and SSH has no rule unless `clientsFrom`,
`gateway.ssh` or `externalSSH` gives it one. The namespace is the
boundary: anyone who can create pods there can set the labels. A `Runner`
with `remote` or a `connection` pointing at this Gitea isn't one of them;
admit its namespace with `clientsFrom`.

`clientScope: Cluster` opts out of this, admitting any pod labelled
`hyperspike.io/role: runner` or `woodpecker`, in any namespace, as
operators before it did. That keeps remote Runners and pods that haven't
been relabelled yet working, but also admits every CI job pod in the
cluster, which runs whatever code its workflow does. `clientScope: Forge`
is the scoping above.

Left unset, `clientScope` is `Forge` for a Gitea created with this release
or later, and `Cluster` for one that already existed, so upgrading the
operator doesn't cut off the runners it admitted before; the Gitea's
`status.clientScope` says which, and a Warning event
(`NetworkPolicyClientScope`) on an existing Gitea suggests narrowing it.
To move an existing Gitea to `Forge`, set it once its runner, job and
Woodpecker server pods have restarted with the new labels, and admit any
`Runner` with `remote` or a `connection` through `clientsFrom` first.
Until those pods have restarted they can't reach Gitea (and Woodpecker
its database), and jobs running in them fail.

Woodpecker's workflow pods clone over Gitea's HTTP port and aren't
labelled by the operator; admit their namespace with `clientsFrom`.

`ingressFrom` defaults by ingress class: the `ingress-nginx` namespace for
`nginx`, and namespaces labelled `network.openshift.io/policy-group: ingress`
for `openshift-default`. Other classes and `spec.gateway` have no default:
set it, or the Ingress or Gateway can't reach Gitea (a Warning event says
so). `operatorsFrom` defaults to the `postgres-operator` (Zalando) or
`cnpg-system` (CloudNativePG) namespace and `valkey-operator-system`.

Disabling `networkPolicy` deletes the policies.

The operator's own metrics endpoint has an optional NetworkPolicy too; see
[Monitoring](monitoring.md#the-operators-metrics).

## Credentials

| Credential | Where | Rotation |
|------------|-------|----------|
| Site administrator `gitea`: password, API token and user ID | Secret `<name>-admin` | Generated once. The Secret is the source of truth: anvil keeps the password in the database matching it, so editing the Secret changes the password within a minute or two, without a restart, and a change made in the web UI is reset (anvil logs a warning when it does). The same goes for demoting, deactivating or barring the account from signing in. If it's renamed, anvil renames it back within a minute or so, without a restart, unless it owns packages or another user has taken the name. anvil finds the account by the user ID the operator records in the Secret's `id` key, and never makes another user the admin: a user who registers the name `gitea` after a rename is left alone, and the pod doesn't start until that user is renamed or deleted. |
| Gitea's `SECRET_KEY`, `INTERNAL_TOKEN`, JWT secrets | the data volume's `app.ini` | Generated on first start and kept; carried over by a [restore](backup-restore.md#restoring). |
| Database user | the Postgres operator's Secret | Managed by the Postgres operator. |
| Valkey password | Secret `<name>-valkey` | Managed by the Valkey operator. |
| Commit signing key | Secret `<name>-signing` | Generated once with `signing` and no `secretRef`; delete the Secret to replace it. With `secretRef`, copied from that Secret whenever it changes. See [Commit signing](#commit-signing). |
| `/metrics` bearer token | Secret `<name>-metrics-token` | Generated once with `prometheus: true`; delete the Secret to replace it. |
| Object storage key | Secret `<name>-object` | Replaced weekly; the old key works for a day more. None with IRSA or Pod Identity. |
| `User` passwords | Secret `<user>-password`, or the one `spec.password` names | Read when the account is created. |
| Access tokens | one Secret per token | Replaced when its Secret is deleted or its scopes change. |

Secrets a spec references (SMTP, `configFrom`, the search URL, the signing
key, webhook and Actions secrets) are watched, so editing them applies without touching the
resource that names them.

The operator's own cache holds Secrets and ConfigMaps without their data, and
reads secret values from the API server only when it uses them.

## Commit signing

The forge makes some commits itself: a repository's initial commit, edits
in the web editor, merges, and wiki pages. `spec.signing` has it sign
them with an instance key. Set it, even empty, to turn signing on:

```yaml
spec:
  signing: {}
```

The operator generates an Ed25519 SSH key, keeps it in the `<name>-signing`
Secret and signs as `Gitea` (or `Forgejo`) `<noreply@` the instance's host`>`.
To use your own key, or OpenPGP:

```yaml
spec:
  signing:
    format: openpgp          # ssh (the default) or openpgp
    secretRef:               # leave out to have a key generated
      name: forge-signing
      key: private.asc       # an armored OpenPGP secret key, or an OpenSSH private key for ssh
    name: Forge              # defaults to the OpenPGP key's user ID
    email: forge@example.com
```

The key mustn't have a passphrase. The operator checks it and copies it into
`<name>-signing`, which the pod mounts. An SSH key is mounted read-only in
the forge container. An OpenPGP key is imported, before the forge starts,
into a keyring at `/data/git/.gnupg` on the data volume. The keyring keeps
earlier keys, so commits they signed still verify. A new key, a
change to the referenced Secret, or a new format rolls the pod. While the
referenced key is missing or can't be used, `SigningReady` is False and the
pod goes on signing with the key it has.

SSH signing needs Gitea 1.25 or later; every Forgejo release the operator
supports has it. On an older Gitea, use `format: openpgp`: with `ssh`,
`SigningReady` is False and the forge doesn't sign, since it can't use the
SSH key it has.

A generated OpenPGP key takes `name` and `email` as its user ID, so they
can't contain `(`, `)`, `<` or `>`; with one, `SigningReady` is False.

Which commits are signed, and when, is the forge's own `[repository.signing]`
policy (`INITIAL_COMMIT`, `CRUD_ACTIONS`, `MERGES`, `WIKI`), which
[`config`](configuration.md) sets:

```yaml
spec:
  config:
    - section: repository.signing
      settings:
        MERGES: always
        WIKI: always
```

The operator owns that section's key and identity settings (`SIGNING_KEY`,
`SIGNING_NAME`, `SIGNING_EMAIL`, `SIGNING_FORMAT` and `FORMAT`).

The forge publishes the public key at `/api/v1/signing-key.gpg` (OpenPGP),
or for SSH at `/api/v1/signing-key.pub` (Gitea) or `/api/v1/signing-key.ssh`
(Forgejo), and marks commits signed with it as
verified. To trust them outside the forge, import the OpenPGP key with `gpg
--import`, or add the SSH key to git's allowed signers file:

```sh
echo "forge@example.com $(curl -s https://git.example.com/api/v1/signing-key.pub)" >> ~/.config/git/allowed_signers  # .ssh on Forgejo
git config --global gpg.ssh.allowedSignersFile ~/.config/git/allowed_signers
git log --show-signature
```

## The operator's permissions

The manager's ClusterRole is generated from the controllers' RBAC markers
([`config/rbac/role.yaml`](../../config/rbac/role.yaml)). It's cluster-wide,
since instances can be in any namespace and the manager applies its own
CRDs; `--watch-namespaces` limits where it acts, not what RBAC allows. It
can create CRDs and patch only its own, and can't delete any.

In the cloud, the operator's identity needs the permissions listed in the
[object storage](../object-storage/README.md) pages, and nothing else.

## Supply chain

Every release artifact (the operator and anvil images, the chart, the OLM
bundle and catalog, and `install.yaml`) is signed with cosign or carries
SLSA build provenance, or both, and the chart also has a GPG `.prov`; see
[Verifying releases](../signing.md).
