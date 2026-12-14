# Pods and scheduling

The Gitea pod runs from a one-replica StatefulSet `<name>`, with:

- init containers that prepare the data volume and write `app.ini`, then,
  for a [restore](backup-restore.md#restoring), anvil restoring the backup,
  and last the forge binary migrating the database;
- the forge container, `gitea`;
- the anvil sidecar.

Changing any of the settings below rolls the pod.

## Resources

```yaml
spec:
  resources:                 # the forge container and its migrate init container
    requests: {cpu: 500m, memory: 1Gi}
    limits:   {memory: 2Gi}
  anvilResources:            # the anvil sidecar and anvil's init containers
    requests: {cpu: 10m, memory: 64Mi}
    limits:   {memory: 256Mi}
```

Unset, the containers have no requests or limits. Gitea's memory grows with
repository size and concurrent git operations; bleve indexing and large
migrations need more. anvil is idle most of the time, but compresses and
uploads during [backups](backup-restore.md), so give it room if you set a
limit. Resource claims aren't supported.

Postgres resources are under `spec.postgres.resources`; see
[Database and cache](database.md).

## Placement

```yaml
spec:
  nodeSelector:
    node.example.com/public-ip: "true"
  tolerations:
  - key: dedicated
    value: git
    effect: NoSchedule
  affinity:
    nodeAffinity: { ... }
  topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        app.kubernetes.io/instance: gitea   # every Gitea pod has this label
  priorityClassName: high-priority
```

The data volume is `ReadWriteOnce`, so with zonal storage the pod stays in
the zone its volume was created in.

## DNS and host aliases

```yaml
spec:
  hostAliases:               # added to /etc/hosts
  - ip: 10.0.0.5
    hostnames: [mirror.internal]
  dnsPolicy: ClusterFirst    # the default
  dnsConfig:
    options:
    - name: ndots
      value: "2"
```

Use `hostAliases` for mirror, webhook or OAuth2 hosts that DNS doesn't
resolve. With `dnsPolicy: None`, `dnsConfig` must list the nameservers, and
the forge must still resolve the database and cache Services.

## Extra volumes and containers

For what the operator doesn't model, such as custom templates, branding, an
extra CA bundle or a log shipper:

```yaml
spec:
  extraVolumes:
  - name: branding
    configMap:
      name: gitea-branding
  extraVolumeMounts:         # on the forge container
  - name: branding
    mountPath: /data/gitea/custom/public/assets/img
  extraInitContainers:       # after the operator's, before the forge starts
  - name: fetch-theme
    image: registry.example.com/theme:1
  extraContainers:           # beside the forge and anvil
  - name: shipper
    image: fluent/fluent-bit:4.0
```

- **Collisions.** A volume or container named like one of the operator's,
  a mount at a path the forge container already mounts something at, or a
  mount of a volume the pod doesn't have is refused: `Ready` is False with
  `PodSpecInvalid`, and the running pod is left as it is until the spec is
  fixed. Mounting below one of the operator's paths, such as under
  `/data/gitea/custom`, is fine.
- **Secrets and ConfigMaps** in `extraVolumes` aren't watched. The kubelet
  updates mounted ones in place within a minute or so, except through
  `subPath`, but the pod isn't rolled, and the forge reads some files, such
  as templates, only when it starts. Restart the pod, or change a
  `podAnnotations` value, to pick up a change.
- **Security.** With [`rootless`](#rootless), an extra container without a
  `securityContext` gets the restricted one the operator's containers have.
  One with its own must still meet the `restricted` Pod Security Standard,
  and on OpenShift the `restricted-v2` SCC.
- **Resources** are the containers' own: `anvilResources` doesn't apply.
- **Network.** Extra containers share the pod's network. With a
  [NetworkPolicy](security.md#networkpolicies), which restricts ingress
  only, a port a sidecar listens on isn't reachable from outside the pod.

## Labels and annotations

```yaml
spec:
  podLabels:
    team: platform
  podAnnotations:
    backup.velero.io/backup-volumes: data
```

The operator's own labels (`app.kubernetes.io/*`, which select the pod) and
annotations (such as `hyperspike.io/config-hash`) win over yours.

## Private registries

```yaml
spec:
  image: registry.example.com/mirror/gitea:1.27.3
  imagePullSecrets:
  - name: registry-credentials
```

The Secrets are used for the forge and anvil images. The anvil image is
`ghcr.io/hyperspike/anvil:<operator version>` (with `-forgejo` for
Forgejo); there's no field on the `Forge` to move it, but the operator's
[`--image-registry`](../installation.md#mirrored-and-air-gapped-registries)
pulls it, and every other image the operator defaults, from a mirror.

## ServiceAccount

Gitea runs as the ServiceAccount `<name>`. To bind a workload identity
(GKE Workload Identity, AKS workload identity) for something Gitea reaches
itself:

```yaml
spec:
  serviceAccountAnnotations:
    iam.gke.io/gcp-service-account: gitea@project.iam.gserviceaccount.com
```

Keys under `hyperspike.io/` are ignored, as is
`eks.amazonaws.com/role-arn` while object storage uses `irsa` or
`podIdentity`: the operator sets those.

## Rootless

```yaml
spec:
  rootless: true
```

Runs the `-rootless` variant of `spec.image` with every container as UID
1000, no added capabilities and a read-only root filesystem, meeting the
`restricted` Pod Security Standard. See [Security](security.md#rootless-pods).

## Cluster domain

The operator detects the cluster's DNS domain, falling back to
`cluster.local` (or the manager's `CLUSTER_DOMAIN`). Set `spec.clusterDomain`
if detection picks the wrong one; it goes into certificates' names.
