# Monitoring

## Instance metrics

```yaml
spec:
  prometheus: true
  prometheusLabels:
    release: kube-prometheus-stack   # whatever your Prometheus selects on
```

With the [Prometheus operator](https://prometheus-operator.dev) installed,
`prometheus: true`:

- turns on Gitea's `/metrics` endpoint (`[metrics] ENABLED`, with issue
  counts by repository), protected by a bearer token the operator generates
  into the Secret `<name>-metrics-token`, and adds the Service
  `<name>-metrics` and a ServiceMonitor `<name>` that scrapes with that
  token, over HTTPS when `spec.tls` is set;
- serves the [anvil sidecar's metrics](#anvil) on port 8443 of the pod
  (`anvil-metrics`), over HTTPS with a certificate anvil makes itself and
  the same token, and scrapes them through the same Service and
  ServiceMonitor;
- adds the Service `<name>-db-metrics` and a ServiceMonitor `<name>-db` for
  the database: with `zalando`, a
  [postgres-exporter](https://github.com/prometheus-community/postgres_exporter)
  sidecar the operator adds to the database pods; with `cnpg`, the exporter
  CloudNativePG runs in every instance;
- with `valkey`, turns on the Valkey operator's metrics for the cache.

Without the Prometheus operator's ServiceMonitor CRD, the forge still runs
and serves its metrics, but no ServiceMonitors are created:
`MonitoringReady` is False with reason `PrometheusOperatorMissing` until the
operator is installed or `prometheus` is turned off.

`prometheusLabels` are added to every ServiceMonitor, so your Prometheus's
`serviceMonitorSelector` picks them up. Every series scraped for the forge,
anvil and the database carries a `forge` label with the Forge's name, which
the [dashboards and alerts](#dashboards-and-alerts) select on.

Gitea serves `/metrics` on the same port as everything else, so without the
token it would be public through the Ingress or Gateway; requests without it
get a 401. To scrape it from another Prometheus, send
`Authorization: Bearer <token>` with the token from `<name>-metrics-token`.
Deleting that Secret makes a new token and rolls the pod. With
`prometheus` set, the operator owns `[metrics] ENABLED` and `TOKEN`, so they
can't be set through `spec.config`. `spec.networkPolicy.metricsFrom` limits
which in-cluster clients reach the ports at all.

Gitea and Forgejo export counts (users, repositories, organizations, issues
open and closed, comments, releases, webhooks and so on), `gitea_build_info`
with the running version, and Go runtime and process metrics. Neither
exports request rates, queues or Actions jobs.

### anvil

anvil, the sidecar in the forge's pod, serves controller-runtime's metrics
for its `auth` (login sources) and `backup` controllers, Go runtime and
process metrics, and its own:

| Metric | |
|--------|---|
| `anvil_backups_total{result}` | Backups it wrote: `completed` or `failed`. |
| `anvil_backup_duration_seconds` | How long completed backups took (histogram). |
| `anvil_backup_size_bytes` | Size of the latest completed backup. |
| `anvil_backup_last_success_timestamp_seconds` | When it last completed one. |
| `anvil_forge_restarts_total{result}` | Restarts of the forge to load changed login sources: `restarted`, or `failed` after five tries. |
| `anvil_admin_syncs_total{result}` | Checks of the admin account against its Secret, every few seconds: `ok`, `reset` (it changed the account back, including renaming it back) or `failed`. |

They count from when the pod started, so a restart resets them. The
operator reports what has to outlast one, such as when the last backup
completed (below). Without `spec.prometheus`, anvil serves no metrics.

## Health

Each kind's `Ready` condition is the quickest signal:

```sh
kubectl get forge,users,orgs,repoes,runners,auths -A
kubectl get forge -A -o wide        # adds the reason
```

The operator exports each one as `forge_operator_resource_ready`, and a
Forge's backups as `forge_operator_backup_last_success_timestamp_seconds`
and `forge_operator_backups` (see [the operator's
metrics](#the-operators-metrics)); `ForgeNotReady`, `ForgeResourceNotReady`
and `ForgeBackupLate` [alert](#dashboards-and-alerts) on them. The reason
and message stay in the condition, which `kubectl describe` shows.

## Logs

The operator and the `anvil` sidecar log JSON, one object per line. The
forge container logs Gitea's or Forgejo's own text format, since neither
can write JSON:

```sh
kubectl logs <name>-0 -c anvil
```

## The operator's metrics

The manager serves controller-runtime metrics (reconcile counts, errors and
durations, work queue depth) over HTTPS on port 8443 of the Service
`forge-operator-controller-manager-metrics-service`. Only callers the API
server allows to `get` the `/metrics` URL can read them: bind the
`forge-operator-metrics-reader` ClusterRole to your Prometheus's
ServiceAccount.

With Helm, `prometheus.enabled: true` adds a ServiceMonitor for it, and
`certManager.enabled: true` serves the endpoint with a cert-manager
certificate that the ServiceMonitor verifies; otherwise the manager uses a
self-signed certificate.

With the bundle, the `[PROMETHEUS]` and `[CERTMANAGER]` sections of
[`config/default/kustomization.yaml`](../../config/default/kustomization.yaml)
do the same, and `[NETWORK-POLICY]` adds a NetworkPolicy that lets only
namespaces labelled `metrics=enabled` reach the manager. Label Prometheus's
namespace before turning it on, or its scrapes stop:

```sh
kubectl label namespace monitoring metrics=enabled
```

Useful series:

| Metric | |
|--------|---|
| `controller_runtime_reconcile_errors_total{controller="forge"}` | Failed reconciles, per controller. |
| `controller_runtime_reconcile_time_seconds` | Reconcile duration. |
| `workqueue_depth` | Work waiting, per controller. |
| `forge_operator_resource_ready{kind, namespace, name}` | 1 when the resource's `Ready` condition is True, for every Forge, User, Org, Repo, MigrateRepo, Runner, Auth, OAuthApp, Woodpecker and WoodpeckerAgent. |
| `forge_operator_forge_info{namespace, name, flavor, version, image}` | A Forge's flavor (`gitea` or `forgejo`) and the version it runs. |
| `forge_operator_backups{namespace, name, phase}` | A Forge's Backups by phase. |
| `forge_operator_backup_last_success_timestamp_seconds` | When its latest Backup completed; 0 while none has. Only with `spec.backup`. |
| `forge_operator_backup_last_schedule_timestamp_seconds` | When its schedule last created a Backup. Not while suspended. |
| `forge_operator_object_key_created_timestamp_seconds` | When the object storage access key it uses was made; keys rotate weekly. Not with IRSA, Pod Identity or workload identity, which use no key. |
| `forge_operator_object_key_rotation_failures_total` | Failed rotations of that key, or deletions of the one it replaced. |
| `forge_operator_runner_queued_jobs{namespace, name}` | Actions jobs queued for an Ephemeral Runner. |
| `forge_operator_runner_pods{namespace, name, state}` | An Ephemeral Runner's pods, `active` or `idle`. |

Only the replica holding the lease reports the `forge_operator_` series.
They name the resource in `namespace` and `name`, so the ServiceMonitor
scrapes with `honorLabels: true`, as the chart's and `config/prometheus`'s
do; without it Prometheus renames them `exported_namespace`.

## Dashboards and alerts

The operator ships two Grafana dashboards and a set of Prometheus alerts in
[`config/monitoring`](../../config/monitoring):

- **Forge**: one Forge, picked by namespace and name. Its counts over time,
  open issues by repository, CPU, memory and restarts of the forge and
  anvil, backups (time since the last one, phases, duration, size), anvil's
  login source reconciles and admin checks, and the database (connections,
  size, transactions; with either `zalando` or `cnpg`) and Valkey.
- **Forge operator**: which resources aren't ready, the Forges and their
  versions, reconcile rates, errors and latency per controller, work queues,
  the leader, object storage key ages and rotation failures, and Ephemeral
  Runner queues and pods.

Both need the operator's metrics scraped as well as each Forge's
(`spec.prometheus`).

| Alert | Fires when |
|-------|------------|
| `ForgeNotReady` | A Forge's `Ready` condition has been False for 15 minutes. |
| `ForgeScrapeFailing` | The forge, anvil or database exporter of a Forge hasn't been scraped for 10 minutes. |
| `ForgeResourceNotReady` | Any other resource hasn't been ready for 30 minutes. |
| `ForgeBackupLate` | A scheduled backup hasn't completed two hours after it was due. |
| `ForgeBackupFailed` | anvil failed to write a backup in the past two hours. |
| `ForgeObjectKeyRotationFailing` | The access key failed to rotate more than once in three hours. |
| `ForgeObjectKeyStale` | The access key is over 8 days old, a day past its rotation. |
| `ForgeRunnerJobsQueued` | Jobs have waited 15 minutes for an Ephemeral Runner. |
| `ForgeAnvilRestartFailed` | anvil couldn't restart the forge after changing a login source. |
| `ForgeAnvilAdminSyncFailing` | Every admin account check has failed for 15 minutes. |
| `ForgeOperatorReconcileErrors` | A controller has kept failing for 30 minutes. |
| `ForgeOperatorNoLeader` | No manager replica has held the lease for 10 minutes. |

With Helm:

```yaml
prometheus:
  enabled: true            # scrape the operator
monitoring:
  dashboards:
    enabled: true          # a ConfigMap labelled grafana_dashboard: "1"
    namespace: monitoring  # where Grafana's sidecar looks, if not everywhere
  alerts:
    enabled: true
    labels:
      release: kube-prometheus-stack   # what your ruleSelector picks up
```

`monitoring.dashboards.grafanaOperator.enabled` creates `GrafanaDashboard`s
for the [Grafana operator](https://grafana.github.io/grafana-operator/)
instead, for the instances `instanceSelector` picks.

With kustomize, apply `config/monitoring` into Grafana's namespace and add
your Prometheus's rule labels to the PrometheusRule:

```sh
kubectl apply -n monitoring -k config/monitoring
```

The dashboards are generated by `hack/grafana/generate.py` (`make
grafana-dashboards`) and the alerts have promtool tests in `test/alerts`
(`make test-alerts`). To change them for your cluster, copy them rather
than editing what the chart installs.
