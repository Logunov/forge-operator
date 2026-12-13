# Design: agent runners

Status: ready for review · Phase 1 of the [software factory plan](software-factory.md)

## Summary

`Runner.spec.agent` turns a Runner with the Kubernetes backend into a sandbox for AI agents. Every job already runs in a pod of its own, and the agent block adds three limits to those pods:

1. **Isolation.** A RuntimeClass, such as gVisor or Kata, so a job that escapes its container lands in a sandboxed kernel, not on the node.
2. **A deadline.** A hard limit on how long a job pod lives, enforced by the kubelet, mirroring Copilot's 59-minute cap.
3. **Default-deny egress.** A job can reach only the forge, a model gateway, cluster DNS and the hosts the spec names. On Cilium this is a CiliumNetworkPolicy with DNS-aware FQDN rules. Without Cilium it is a plain NetworkPolicy, and FQDN entries are refused.

The model gateway, such as agentgateway or LiteLLM, holds the model provider's keys and runs outside the Runner's namespace. Job pods get its URL as `MODEL_GATEWAY_URL` and never see a key. The bot's forge token reaches the job as an Actions secret (see [bot users](software-factory-bot-users.md)), so the Runner holds no credentials of its own.

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: agents
spec:
  org: {name: platform}
  backend: Kubernetes
  mode: Ephemeral                  # Persistent on Forgejo; see below
  labels: ["agent:kubernetes://ghcr.io/acme/agent-tools:1.4"]
  agent:
    runtimeClassName: gvisor
    maxDurationMinutes: 60
    egress:
      modelGateway:
        service: {name: agentgateway, namespace: ai}
        port: 8080
      fqdns:
      - {name: proxy.golang.org}
      - {pattern: "*.npmjs.org"}
      cidrs: []
```

## Background

- **gitea-runner's Kubernetes backend** (v6.1.0, `docs/kubernetes.md`, `act/container/kubernetes.go`) starts each job as a pod in the runner's namespace. `kubernetes.pod_template` in `config.yaml` is merged into every job pod as a whole manifest, metadata included, like a strategic merge patch. A container named `job` merges into the job container. Job pods mount no ServiceAccount token unless the template asks for one, and they carry `app.kubernetes.io/managed-by: gitea-runner` and `com.gitea.runner.uuid`. By default, the runner copies files into the job over `pods/exec`. The `auto` and `direct` transfer modes instead have the job fetch them from the runner pod.
- **Forgejo.** Ephemeral runners on Forgejo run forgejo-runner, which has no Kubernetes backend, and the Runner reports `KubernetesBackendUnsupported`. Persistent runners on Forgejo run gitea-runner, which does have one. Persistent with the Kubernetes backend is still one pod per job: only the runner pod persists, and it runs no jobs itself. Forgejo gets the same sandbox through `mode: Persistent`.
- **The forge's ingress policy** (`giteaNetworkPolicy`) admits pods labelled `hyperspike.io/role: runner`, `hyperspike.io/instance` and `hyperspike.io/instance-namespace` (the Forge's name and namespace) to the forge's HTTP and SSH ports, from the namespaces of the Runners that register with it. Woodpecker servers are admitted the same way by `hyperspike.io/role: woodpecker`. Runner pods and Kubernetes-backend job pods carry these labels. The namespace is the boundary, since anyone who can create pods there can set the labels.
- **No Cilium support exists yet.** The operator writes only `networking.k8s.io` NetworkPolicies, for ingress. Optional APIs are detected through the RESTMapper, as `detectGatewayAPI` does in `gitea_gateway.go`.
- **The egress pattern** comes from the [report](../reports/Code%20factories%20for%20forge%20operator.md#kubernetes-now-has-a-standard-sandbox-and-the-egress-pattern-is-settled). Default-deny makes the gateway the only way out. Cilium's DNS proxy closes off DNS exfiltration through cluster DNS, which agent-sandbox [#1045](https://github.com/kubernetes-sigs/agent-sandbox/issues/1045) records. The forge is the one destination the operator controls, so forge access uses the bot's own scoped token, with no gateway in between.

## Goals

- An agent job can reach the forge, the model gateway and the listed hosts, and nothing else: not the internet, other namespaces or the Kubernetes API.
- A job pod is never running without that policy in place, not even briefly.
- Gitea and Forgejo get the same boundary.
- Model keys never enter a job pod.
- A cluster that can't enforce the spec says so and runs no jobs.

## Non-goals

- **Deploying the gateway.** agentgateway, LiteLLM or any other gateway is the user's to run. The docs give recipes.
- **Egress control for the runner pod.** It needs the API server, the forge, and wherever `uses:` actions come from, which is `github.com` unless the forge sets `DEFAULT_ACTIONS_URL`. It runs no job code. Restricting it is a separate change.
- **Agent sandboxing on the Docker backend.** Docker-in-pod puts every job in one pod with a Docker daemon, which a per-job policy can't separate. `agent` requires `backend: Kubernetes`.
- **Job resources and node placement.** A general `jobTemplate`-style field for every Kubernetes-backend Runner is separate from this design. `agent` sets only what the sandbox needs.
- **Per-call identity at the gateway.** Phase 1 identifies callers by network position only. See [later](#later-caller-identity-at-the-gateway).

## API

### `RunnerSpec`

```go
// agent runs each job in a sandbox for AI agents: a RuntimeClass, a
// deadline, and egress limited to the forge, a model gateway, cluster
// DNS and the hosts listed. It needs backend Kubernetes, which on
// Forgejo needs mode Persistent. Changing it rolls the runner pods; jobs
// already running keep the policy they started with until they end.
// +optional
Agent *RunnerAgent `json:"agent,omitempty"`
```

CEL on `RunnerSpec`: `!has(self.agent) || (has(self.backend) && self.backend == 'Kubernetes')`, with the message "agent needs backend Kubernetes". Also, `!has(self.agent) || !has(self.config) || !has(self.config.timeoutMinutes) || self.config.timeoutMinutes <= self.agent.maxDurationMinutes`, with the message "config.timeoutMinutes can't exceed agent.maxDurationMinutes".

### `RunnerAgent`

```go
type RunnerAgent struct {
    // runtimeClassName is the RuntimeClass job pods run with, such as
    // gvisor or kata. Unset uses the cluster's default runtime. A
    // RuntimeClass that doesn't exist stops the Runner with
    // RuntimeClassNotFound.
    // +kubebuilder:validation:MaxLength=253
    // +optional
    RuntimeClassName string `json:"runtimeClassName,omitempty"`

    // maxDurationMinutes is the longest a job pod may run before the
    // kubelet stops it (activeDeadlineSeconds). gitea-runner's own job
    // timeout defaults to the same, so the job is reported as failed
    // rather than lost. Defaults to 60.
    // +kubebuilder:default:=60
    // +kubebuilder:validation:Minimum=1
    // +kubebuilder:validation:Maximum=1440
    // +optional
    MaxDurationMinutes int32 `json:"maxDurationMinutes,omitempty"`

    // egress is where job pods may connect, besides the forge and
    // cluster DNS, which are always allowed.
    // +optional
    Egress RunnerAgentEgress `json:"egress,omitempty"`
}

type RunnerAgentEgress struct {
    // modelGateway is the Service that proxies model requests and holds
    // the provider keys. Job pods may connect to it, and get its URL as
    // MODEL_GATEWAY_URL.
    // +optional
    ModelGateway *ServicePortRef `json:"modelGateway,omitempty"`

    // fqdns are hosts outside the cluster that job pods may connect to,
    // such as package mirrors. They need Cilium: without it, the Runner
    // stops with CiliumRequired rather than allowing more or less than
    // listed.
    // +listType=atomic
    // +kubebuilder:validation:MaxItems=64
    // +optional
    FQDNs []EgressFQDN `json:"fqdns,omitempty"`

    // cidrs are address ranges job pods may connect to, for hosts with
    // fixed addresses. They work with any NetworkPolicy implementation.
    // +listType=set
    // +kubebuilder:validation:MaxItems=64
    // +kubebuilder:validation:items:MaxLength=43
    // +kubebuilder:validation:items:XValidation:rule="isCIDR(self)",message="must be a CIDR"
    // +optional
    CIDRs []string `json:"cidrs,omitempty"`
}

// EgressFQDN is a host, or a pattern of hosts, and the ports allowed to
// it.
// +kubebuilder:validation:XValidation:rule="has(self.name) != has(self.pattern)",message="set one of name and pattern"
type EgressFQDN struct {
    // name is an exact host name, such as proxy.golang.org.
    // +kubebuilder:validation:MaxLength=253
    // +optional
    Name string `json:"name,omitempty"`

    // pattern is a host name with "*" wildcards, such as "*.npmjs.org".
    // +kubebuilder:validation:MaxLength=253
    // +optional
    Pattern string `json:"pattern,omitempty"`

    // ports allowed to the host. Defaults to 443.
    // +listType=set
    // +kubebuilder:validation:MaxItems=8
    // +optional
    Ports []int32 `json:"ports,omitempty"`
}

// ServicePortRef is a port of a Service, in any namespace.
type ServicePortRef struct {
    // service is the Service. Its namespace defaults to the Runner's.
    // +required
    Service NamespacedName `json:"service"`
    // port is the Service's port number.
    // +kubebuilder:validation:Minimum=1
    // +kubebuilder:validation:Maximum=65535
    // +required
    Port int32 `json:"port"`
    // scheme of the URL job pods get. Defaults to http.
    // +kubebuilder:validation:Enum=http;https
    // +optional
    Scheme string `json:"scheme,omitempty"`
}
```

`NamespacedName` uses the existing ref types in `refs.go`, if one fits, or else a new two-field struct.

### Conditions

`Ready` is False with one of these reasons. While it is False, no runner pods run with the agent config.

| Reason | When |
|---|---|
| `CiliumRequired` | `egress.fqdns` is set and the cluster serves no `cilium.io/v2` `CiliumNetworkPolicy`. |
| `RuntimeClassNotFound` | `runtimeClassName` names a RuntimeClass that doesn't exist. |
| `ModelGatewayNotFound` | `modelGateway.service` doesn't exist, or has no port `port`. |
| `ModelGatewayInRunnerNamespace` | `modelGateway.service` is in the Runner's namespace, where the runner's ServiceAccount can exec into its pods. |
| `KubernetesBackendUnsupported` | Unchanged: Forgejo with `mode: Ephemeral`. The message now points at `mode: Persistent`. |

## Design

### Job pods

The operator renders `kubernetes.pod_template` into the runner's `config.yaml`, which it already writes (`runnerConfigFile` in `runner_config.go`):

```yaml
kubernetes:
  pod_template:
    metadata:
      labels:
        hyperspike.io/role: runner            # with the next two, the forge's ingress policy admits it
        hyperspike.io/instance: git
        hyperspike.io/instance-namespace: forge
        hyperspike.io/runner: agents          # the egress policy selects it
        hyperspike.io/runner-job: "true"
    spec:
      runtimeClassName: gvisor
      activeDeadlineSeconds: 3600
      automountServiceAccountToken: false     # the default, but set explicitly
      enableServiceLinks: false               # no other Services' addresses in env
      containers:
      - name: job
        env:
        - {name: MODEL_GATEWAY_URL, value: "http://agentgateway.ai.svc:8080"}
```

- **Labels.** Job pods get `hyperspike.io/runner` and `hyperspike.io/runner-job`, which are new, rather than the runner pods' `labels(runner.Name)`. That set is the runner StatefulSet's selector, and a StatefulSet adopts orphan pods matching its selector. `hyperspike.io/role: runner` with the Forge's `hyperspike.io/instance` and `hyperspike.io/instance-namespace` lets job pods reach the forge's HTTP and SSH ports under the forge's ingress policy, from the Runner's namespace. Job pods of Kubernetes-backend Runners without `agent` carry them too.
- **Deadline.** `activeDeadlineSeconds` is `maxDurationMinutes × 60`. gitea-runner's `runner.timeout` is set one minute shorter, unless `config.timeoutMinutes` is lower still. The runner then cancels the job and reports it as failed before the kubelet kills the pod.
- **Transfer mode.** It stays at the default, `pods/exec`, so a job never needs to connect to the runner pod. If the Runner enables the cache, the egress policy allows job pods to reach the runner pod on the cache port. The operator then pins `cache.port` to 8088, because a random port can't be written into a policy.
- **Config hash.** The pod template is part of `config.yaml`, so a change to `agent` changes the runner config hash and rolls the runner pods, as other config changes do.

### Egress policy

The controller writes one policy, named `<runner>-jobs` (the name the job pod Role already uses, for a different kind), owned by the Runner and selecting `hyperspike.io/runner: <name>` and `hyperspike.io/runner-job: "true"` in the Runner's namespace. It allows:

| Destination | Ports | How it is selected |
|---|---|---|
| Cluster DNS | 53 UDP and TCP | `kube-system` pods labelled `k8s-app: kube-dns` |
| The forge's pods | `http`, `ssh` | `giteaPodSelector` in the Forge's namespace |
| The forge's `ROOT_URL` host | 443, or the URL's port | FQDN on Cilium; see [the forge's URL](#the-forges-url-from-a-job) |
| The model gateway's pods | the Service port's `targetPort` | the Service's selector, in its namespace |
| The runner pods | the cache port, if the cache is on | `runnerPodLabels` |
| `fqdns` | each entry's ports | Cilium `toFQDNs` |
| `cidrs` | all | `ipBlock` / `toCIDR` |

Everything else, including the Kubernetes API server, is denied.

**On Cilium** (detected through the RESTMapper, like `detectGatewayAPI`), the policy is a `cilium.io/v2` `CiliumNetworkPolicy`:

- **DNS.** The rule to cluster DNS carries an L7 `dns` rule. It allows only the forge's host, the `fqdns` entries, and names under the cluster domain. That closes DNS exfiltration: queries for any other name are refused by Cilium's DNS proxy before they reach CoreDNS, which would forward them upstream. Cluster-domain names are allowed because resolv.conf search paths expand short names into them (`ndots:5`), and CoreDNS answers those itself. The cluster domain is the one the operator already uses for the Forge, `Forge.spec.clusterDomain`, or the detected domain.
- **FQDNs.** `toFQDNs` with `matchName` or `matchPattern`, and the listed ports. Cilium allows the IPs that its DNS proxy saw resolved for those names, which is why the DNS rule must also list them.
- **In-cluster destinations.** Forge pods, gateway pods and runner pods are allowed with `toEndpoints`, using the namespace label `k8s:io.kubernetes.pod.namespace`.

**Without Cilium**, it is a `networking.k8s.io/v1` NetworkPolicy with `policyTypes: [Egress]` and the same peers. Host names can't be expressed:

- `fqdns` set: no policy is written, the agent pod template isn't rendered, the runner pods are scaled to zero, and `Ready` is False with `CiliumRequired`.
- The forge's `ROOT_URL` host: see the next section.

If Cilium is installed after the Runner, a reconcile triggered by the CRD appearing replaces the NetworkPolicy with a CiliumNetworkPolicy. The operator's cache must therefore start watching the Cilium kind once it is served, as Gateway API detection does now.

### Ordering

A job pod must never exist without its policy. NetworkPolicies select pods by label, and the labels are on the pod from creation, so it is enough that the policy exists before the first job pod. The controller:

1. writes the egress policy, and checks the RuntimeClass and the gateway Service;
2. only then writes `config.yaml` with the agent pod template;
3. only then lets runner pods run: the StatefulSet's replicas for Persistent, and job-pod creation for Ephemeral.

If step 1 fails, the controller doesn't move on, and a Runner that already has runner pods keeps the config it had. On a change to `agent` (a new FQDN, say), the policy is updated before the runner config, so pods started from the new config are never under the old policy. Jobs from the old config, under a policy that just got wider or narrower, finish under the new policy.

### The forge's URL from a job

actions/checkout, and most agent tools, use the URL the forge gives the job (`github.server_url`), which is the forge's `ROOT_URL`. With an ingress or Gateway, that is the public host, so a job connects to the ingress's address, not to the forge's pods.

- **On Cilium**, the `ROOT_URL` host is added to the FQDN and DNS rules, which covers wherever it resolves.
- **Without Cilium**, the operator can't allow a host name. When the Forge has no ingress, `ROOT_URL` is the in-cluster Service and the forge-pods rule covers it. When it has one, the controller allows the ingress controller's pods (the same peers `ingressPeers` admits). That works only if the cluster routes traffic for the load balancer's address to those pods inside the cluster, which kube-proxy does for a LoadBalancer Service's `status.loadBalancer.ingress` IPs, but not for every cloud load balancer. The Phase 0 spike decides whether that is reliable enough. If it isn't, a Forge with an ingress and no Cilium also reports `CiliumRequired`.

### Model gateway

The controller reads the gateway Service and watches it, so a changed selector or port updates the policy. It doesn't require the gateway to be agentgateway. Any HTTP proxy that adds provider credentials works, and the docs cover agentgateway and LiteLLM. Those credentials need not be static keys. The Claude and OpenAI APIs accept SPIRE JWT-SVIDs through workload identity federation, so a gateway with a SPIFFE identity can exchange it for short-lived provider tokens. That is the gateway's configuration, not the Runner's. The isolation rules below apply either way, since a federated token is still worth stealing for its lifetime.

`MODEL_GATEWAY_URL` is `<scheme>://<service>.<namespace>.svc:<port>`. Agent CLIs each read their own variable (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and so on). The workflow templates in [agent workflows](software-factory-agent-workflows.md) map it, which keeps per-agent knowledge out of the Runner.

The gateway's namespace must not be the Runner's. The runner's ServiceAccount holds `pods/exec` in its own namespace (`runnerJobRules`), so anything acting as it could exec into a gateway pod there and read the provider keys. A gateway in the Runner's namespace stops the Runner with `ModelGatewayInRunnerNamespace`.

### RBAC

- `cilium.io` `ciliumnetworkpolicies`: get, list, watch, create, update, delete.
- `networking.k8s.io` `networkpolicies`: already granted.
- `node.k8s.io` `runtimeclasses`: get, list, watch, which is cluster-scoped read-only.
- `services` in other namespaces: get, list, watch. Check whether the operator's existing grant covers this when watching a single namespace (`cmd/namespaces.go`). With namespace-restricted watching, a gateway outside the watched namespaces can't be read, and the Runner reports `ModelGatewayNotFound`.

## Testing

- **envtest.**
  - The CEL rules.
  - The rendered pod template: labels, RuntimeClass, deadline, env.
  - The NetworkPolicy for every peer combination, and the CiliumNetworkPolicy with a stub CRD installed.
  - Ordering: no config with the agent template before the policy exists.
  - `CiliumRequired`, `RuntimeClassNotFound`, `ModelGatewayNotFound`, `ModelGatewayInRunnerNamespace`.
  - A Forgejo Ephemeral agent Runner reports `KubernetesBackendUnsupported` with the new message.
- **e2e (`test/e2e`, on the minikube kvm2 environment with Cilium).** An agent Runner on each forge. A workflow checks out the repo, calls the gateway (a stub HTTP server is enough), resolves and fetches an allowed FQDN, and then fails to fetch `example.com`, resolve `example.com`, reach the API server, or reach a pod in another namespace. A job that runs past `maxDurationMinutes` fails.
- **e2e without Cilium.** The same Runner with only `cidrs` works; adding an FQDN gives `CiliumRequired` and no runner pods.

## Rollout

1. **Job pod labels and the forge's ingress policy.** `hyperspike.io/role: runner` and the Forge's instance labels on every Kubernetes-backend Runner's job pods, and the forge's ingress policy narrowed to its own runners and Woodpeckers, from their namespaces. Done in #859.
2. **The `agent` API.** The RuntimeClass and deadline, with no egress yet: pod template, conditions and docs.
3. **NetworkPolicy egress.** Forge, DNS, gateway, CIDRs and runner cache, plus ordering.
4. **CiliumNetworkPolicy.** Detection, FQDNs and DNS rules.
5. **Docs.** `docs/resources/runners.md` (agent runners), and `docs/gitea/agents.md` (the gateway recipes for agentgateway and LiteLLM, and the full issue-to-PR walkthrough with a bot).

## Later: caller identity at the gateway

In Phase 1, the gateway sees requests from job pods with no credential, and can only identify them by source address. That is enough to keep the keys out of the sandbox, but not to attribute model calls to a bot, a repository or a run.

**Actions OIDC** fixes this without new credentials. Forgejo v15 and later (with forgejo-runner ≥ 12.5) give each job a JWT signed by the forge, with repository and workflow claims. Gitea gets the same in 29.0 ([go-gitea/gitea#39052](https://github.com/go-gitea/gitea/pull/39052)). A job then sends that token to the gateway, and agentgateway validates it against the forge's JWKS, so its access logs name the repository and run. The open questions are whether gitea-runner (which Persistent Forgejo runners use) passes Forgejo's OIDC request variables to jobs, and whether agentgateway 1.8's access logs carry JWT claims. Both belong in the Phase 0 gateway spike.

## Later: routing for self-hosted models

These are the Phase 3 items from the [report](../reports/Code%20factories%20for%20forge%20operator.md#kv-cache-aware-routing-makes-self-hosted-models-pay-for-agents). They build on the caller identity above:

- **Affinity keys.** A session key per job (`x-session-id`), and a repository-and-commit key (`x-forge-repo: owner/name@sha`). The gateway derives them from the job's OIDC claims, so agents can't spoof them. llm-d's `session-affinity-filter` reads the first, and `additionalSessionHeaders` the second.
- **`modelGatewayRef` to a `Gateway` or `HTTPRoute`.** The operator writes agentgateway routes only when it detects agentgateway's CRDs. They are `v1alpha1`, so there is no hard dependency.
- **Cache metrics.** Prefix-cache hit rate per repository and bot, read from the gateway's or llm-d's metrics, to show which agents and repositories cache poorly.

llm-d, vLLM and `InferencePool`s remain the user's to run.

## Open questions

- **Escaping through another runner (settled by the Phase 0 spike, [#857](https://github.com/hyperspike/forge-operator/issues/857)).** This design limits the job pod, not what the bot can make other runners do by pushing a workflow. The spike showed that on both forges, so an agent runner alone must never be described as containing an agent that has write access. [`ForgeAgent`](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox) closes it with a home repository and a fork.
- **Cilium DNS rules and search paths.** Refusing names outside the allowlist breaks a resolver that gives up on the first REFUSED, rather than trying the next search domain. glibc and musl both carry on, but check the agent images in the e2e test.
- **The forge's URL without Cilium (Phase 0 spike).** See [above](#the-forges-url-from-a-job). The answer decides whether plain NetworkPolicy can support a Forge with an ingress.
- **Services in other namespaces when watching a set of namespaces.** Should a gateway outside the watched namespaces be allowed? The simplest rule is no.
- **A Runner on a forge the operator doesn't deploy** (`remote`, or `instance.connection`). There are no forge pods to select. The forge's URL becomes an FQDN rule, so this works only on Cilium.
