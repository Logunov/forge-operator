# Status conditions

Every kind reports a `Ready` condition, and some report more. Read them with
`kubectl describe`, or:

```sh
kubectl get forge gitea -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Each condition carries `observedGeneration`: if it's lower than the
resource's `metadata.generation`, the controller hasn't caught up with your
last edit yet. The status reports the same for the resource as a whole in
`status.observedGeneration`, the generation the controller last reconciled;
`kubectl wait`, kstatus, Argo CD and Flux read it to tell whether the
conditions describe the current spec:

```sh
kubectl wait forge/gitea --for=jsonpath='{.status.observedGeneration}'="$(kubectl get forge gitea -o jsonpath='{.metadata.generation}')"
kubectl wait forge/gitea --for=condition=Ready
```

A deprecated `Gitea` reports its `Forge`'s status, observed at the `Gitea`'s
generation once the `Forge` has caught up with its own. When the `Forge` is
managed directly (`Migrated` reason `ForgeManagedDirectly`), edits to the `Gitea`
are observed but not applied: change the `Forge` instead.

## Forge

`Ready` follows the instance's start-up: database, then cache, then pod,
then API. Its reason is the first step still waiting, and `kubectl get forge`
shows it in the `REASON` column. Before anything is provisioned, the operators
the spec needs are checked in the order below; the first one missing is the
reason, and the `Forge` carries on within a minute of it being installed. A
missing Postgres or Valkey operator is also shown on `DatabaseReady` or
`CacheReady`, which return to `Provisioning` once it's installed. The
Prometheus operator and the Gateway API don't hold the `Forge` up: they're
reported on `MonitoringReady` and `GatewayReady`.

| Condition | Status | Reason | Meaning |
|-----------|--------|--------|---------|
| `Ready` | True | `Available` | Gitea's API answers. |
| | False | `Migrating` | A deprecated `Gitea` of the same name is moving its objects to this `Forge`; see [Moving from `Gitea` to `Forge`](../gitea/upgrading.md#moving-from-gitea-to-forge). |
| | False | `PostgresOperatorMissing` | The CRD of `spec.postgres.provider`'s operator isn't installed. |
| | False | `ValkeyOperatorMissing` | `spec.valkey` is set but the Valkey operator's CRD isn't installed. |
| | False | `CertManagerMissing` | `spec.tls` or `spec.ingress.certificate` is set but cert-manager's Certificate CRD isn't installed. |
| | False | `DatabaseNotReady` | Waiting for Postgres. |
| | False | `CacheNotReady` | Waiting for Valkey. |
| | False | `ConfigInvalid` | `config` or `configFrom` can't be applied; see `ConfigReady`. |
| | False | `InstanceNotReady` | Waiting for the Gitea pod. |
| | False | `APIUnavailable` | The pod is up but the API doesn't answer yet. |
| `DatabaseReady` | True / False | `Running` / `Provisioning`, `PostgresOperatorMissing` | The Postgres cluster. |
| `CacheReady` | True / False | `Running` / `Provisioning`, `ValkeyOperatorMissing` | Valkey, with `spec.valkey`. |
| `InstanceReady` | True / False | `PodReady` / `PodNotReady` | The Gitea pod. |
| `ApiToken` | True | `Provisioned` | The admin API token is in `<name>-admin`. |
| `ConfigReady` | True / False | `Applied` / `ConfigInvalid` | `config`, `configFrom` and `indexer`. False names the missing Secret or key; the pod keeps its last good settings. |
| `MailerReady` | True / False | `Configured` / `InvalidCredentials` | `spec.smtp`. False runs Gitea without mail until the Secret is fixed. |
| `SigningReady` | True / False | `Configured` / `SigningKeyInvalid` | `spec.signing`. True names the identity and key the forge signs with. False names the problem; the pod keeps signing with the key it has, or doesn't sign until there is one. |
| `MonitoringReady` | True / False | `Configured` / `PrometheusOperatorMissing` | `spec.prometheus`. False runs the forge and serves its metrics without ServiceMonitors until the Prometheus operator's CRD is installed. |
| `GatewayReady` | True / False | `Accepted` / `Pending`, `GatewayAPIMissing`, … | `spec.gateway`: certificate issued, routes and BackendTLSPolicy accepted. Other reasons come from the Gateway's own route status. |
| `ForgeVersionSupported` | True / False / Unknown | `Supported` / `UnsupportedVersion` / `UnknownVersion` | Whether `spec.image`'s tag is a supported release. Unknown for tags without a version, such as `latest`. |
| `BackupScheduled` | True / False | `Scheduled` / `InvalidSchedule` | `spec.backup.schedule`. |
| `Restored` | True / False | `Restored` / `Restoring`, or the failure | `spec.restore`. |

## Gitea (deprecated)

A `Gitea` carries its `Forge`'s conditions, and one of its own:

| Condition | Status | Reason | Meaning |
|-----------|--------|--------|---------|
| `Migrated` | True | `Mirrored` | The `Forge` runs the instance, and the `Gitea`'s spec is copied to it. |
| | True | `ForgeManagedDirectly` | Something other than the operator writes the `Forge`'s spec, so the `Gitea` is no longer read. Delete it. |

## User, Repo, Runner, OAuthApp

| Reason | Meaning |
|--------|---------|
| `Synced` (True) | Exists in the forge and matches the spec. |
| `GiteaNotFound` | No `Forge` with the name in `spec.instance`. Created when it appears. |
| `GiteaNotReady` | The instance isn't `Ready` yet. |
| `OwnerNotFound`, `OwnerNotReady` | `Repo`, `MigrateRepo`: the `User` or `Org` doesn't exist or isn't ready. |
| `OrgNotFound` | `Runner`: the `Org` doesn't exist. |
| `SyncFailed` | The last attempt failed; the message has the forge's error. Retried with backoff. |

## Org

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | as above | The org exists and matches the spec. |
| `TeamsSynced` | `MemberNotFound` | A team member doesn't exist in the forge yet; applied once they do. |
| | `UnknownUnit` | A team's `unitsMap` names a unit the forge doesn't have; that team is left unchanged. |

## MigrateRepo

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | `Migrated` | The repository exists. |
| | `MigrationFailed`, `OwnerNotFound`, `OwnerNotReady`, `InvalidOwner` | |
| `Synced` | `Synced` / `ImmutableFieldChanged` | Whether the repository matches the spec. `url` and `mirror` can't change after a migration; a change is reported here, and recreating the `MigrateRepo` migrates again. |

## Auth

Written by anvil in the instance's pod.

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | `Synced` | The login source exists and matches. |
| | `SecretError` | The client ID or secret can't be read. |
| | `SourceConflict` | A login source with this name exists and isn't OAuth2. |
| | `Unsupported` | The spec sets something this forge doesn't have, such as `externalIDClaim` on Forgejo. |
| | `DatabaseError`, `SyncFailed`, `DeleteFailed` | Writing to the forge's database failed. |
| `RestartPending` | `ProviderChanged` | Provider settings changed; the forge is restarting to load them. Removed once it has. |

## Backup

`Backup` reports `status.phase` (`Pending`, `Running`, `Completed`,
`Failed`) and `status.message` rather than conditions.
