# Design: forge-operator as a self-hosted software factory

Status: draft · index of the software factory designs · research in the [software factory report](../reports/Code%20factories%20for%20forge%20operator.md)

## Summary

The [report](../reports/Code%20factories%20for%20forge%20operator.md) (#808) surveyed software factories, the platforms where AI agents rather than people write most branches and pull requests. It concluded that the forge, not the agent product, is where policy is enforced, and it proposed nine extensions to forge-operator, in four phases. This document is the plan that came out of that research, plus two proposals added since. It records the decisions, links to one design per proposal, and lists where the plan now differs from the report.

forge-operator stays out of the agent runtime. It never ships an agent CLI or a model server. What it does own: identities agents act as, a sandbox they can't reach out of, a trail that names them, and forge settings that hold up under agent load.

## Designs

| # | Proposal | Design | Phase | Status |
|---|---|---|---|---|
| 1 | Bot identities with scoped, rotating tokens | [software-factory-bot-users.md](software-factory-bot-users.md) | 1 | Ready for review |
| 2 | Agent runner profile, including the model gateway | [software-factory-agent-runners.md](software-factory-agent-runners.md) | 1 | Ready for review |
| 3 | Audit logging and agent attribution | [anvil-forgejo-audit.md](anvil-forgejo-audit.md) | 2 | Draft |
| 4 | Managed MCP server | [software-factory-mcp.md](software-factory-mcp.md) | 2 | Proposed: gitea-mcp on both forges |
| 5 | Agent workflows seeded into repos | [software-factory-agent-workflows.md](software-factory-agent-workflows.md) | 2 | API replaced by 10 |
| 6 | Secretless workload identity (Forgejo) | [software-factory-workload-identity.md](software-factory-workload-identity.md) | 3 | Blocked on a spike |
| 7 | Merge queue | [software-factory-merge-queue.md](software-factory-merge-queue.md) | 3 | Outline |
| 8 | Agent-scale defaults on `Forge` | [software-factory-forge-profile.md](software-factory-forge-profile.md) | 3 | Outline |
| 9 | `AgentRun` on agent-sandbox | [software-factory-agentrun.md](software-factory-agentrun.md) | 4 | Deferred |
| 10 | `ForgeAgent`, a standing agent | [software-factory-agent.md](software-factory-agent.md) | 2 | Outline |
| 11 | Review by blast radius | [software-factory-review-tiers.md](software-factory-review-tiers.md) | 3 | Outline |

"Ready for review" means the API and behaviour are decided and the design can be implemented once it is approved. "Outline" means the shape is set, but the details wait until earlier phases land. "Blocked on a spike" means a Phase 0 experiment decides the API.

## What changed since the report

The report was written before the `Gitea` kind became `Forge` (#810) and before the December Forgejo sweep (#824). Reading Gitea v28.4.0, Forgejo v17.0.2, Forgejo `main` and gitea/runner v6.1.0 for the Phase 1 designs changed these decisions:

1. **`Gitea.spec.*` is now `Forge.spec.*`.** That covers `mcp`, `audit` and `profile`. `Gitea` remains a deprecated alias that migrates to `Forge`.
2. **Bots no longer wait for Gitea 28.** The report made raising the default Gitea image a prerequisite. Bots don't need it: on every version, a bot is a user whose password nobody knows, and the operator mints its tokens with the forge's admin credentials. Both forges allow that (`/users/{username}/tokens` is `reqSelfOrAdmin` on Gitea 1.27.3, Gitea 28.4.0 and Forgejo 17.0.2). Gitea 28's bot type, and Forgejo 18's `is_bot`, which is unreleased, are applied when the forge has them. The Gitea 28 bump is still needed for audit, so it moves to Phase 2.
3. **"Login-disabled user" is out.** On Forgejo, `prohibit_login` rejects API tokens as well as sign-ins (`routers/api/shared/middleware.go`). A login-disabled bot couldn't use its own token.
4. **Repo-limited tokens take only repository and issue scopes.** Forgejo refuses a repo-limited token with any other scope (`services/authz/access_token.go`), so the report's example with `read:user` would fail. The CRD now checks this. On Gitea, which has no repo-limited PATs, a token with `repositories` isn't created at all, and the bot's access is narrowed through repository membership instead.
5. **Tokens reach jobs as Actions secrets.** `Runner.spec.agent.tokenFrom` is dropped. A Runner serves many repositories, so a token in its job pods would reach all of them. An Actions secret is scoped by the forge to one repository or org, and `Repo.spec.actions.secrets` already copies a Kubernetes Secret into one and rewrites it when the Secret changes. Rotation needs nothing new.
6. **Forgejo gets the same sandbox.** The report expected a weaker boundary on Forgejo, because Forgejo's Ephemeral runners use forgejo-runner, which has no Kubernetes backend. Persistent runners on Forgejo use gitea-runner, which has one, and with that backend every job is its own pod. The agent profile therefore needs `backend: Kubernetes`, and on Forgejo it needs `mode: Persistent`. There is no weaker variant.
7. **The sandbox is built from gitea-runner's pod templates.** gitea-runner 6.1 merges `kubernetes.pod_template` into every job pod, metadata included. The operator sets the RuntimeClass, the deadline and its own labels there, and the egress policy selects job pods by those labels.
8. **FQDN allowlists need Cilium and fail closed.** Plain NetworkPolicy can't express host names. On a cluster without Cilium, a Runner that lists FQDNs reports `CiliumRequired` and starts no jobs, rather than running with a policy weaker than the one it declares.
9. **Agents get a resource of their own.** The report had nothing between a CI workflow and `AgentRun`. [`ForgeAgent`](software-factory-agent.md) describes a standing agent, and takes over from `Repo.spec.agentWorkflows` and `AgentTrigger`.
10. **A sandboxed job isn't enough.** A bot with write access can push a branch whose workflow runs on an ordinary runner, with the repository's secrets. The automatic token of a job in that repository allows much the same, by default on both forges. Bots therefore work from forks as restricted users, and agent jobs run in a repository of their own. The Phase 0 spike reproduced the escapes and confirmed the fix on Gitea 1.27.3 and Forgejo 17.0.2 ([#857](https://github.com/hyperspike/forge-operator/issues/857)). See [keeping the agent in its sandbox](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).
11. **SPIFFE is now an identity agents can use everywhere** (follow-up research, 11 Dec 2026; [report addendum](../reports/Code%20factories%20for%20forge%20operator.md#addendum-11-dec-2026-spiffe-is-becoming-the-agent-identity-layer)). The Claude and OpenAI APIs accept SPIRE JWT-SVIDs, agentgateway and ToolHive consume SVIDs, and Agent Substrate gives every actor one. Neither forge supports SPIFFE natively. Two consequences:
    - The workload identity spike also tries a SPIRE OIDC issuer.
    - The model gateway may federate instead of holding provider keys.

    Neither changes a Phase 1 API.

## Phases

Each phase ships on its own. Each PR follows the usual rules: both forges handled (`isForgejo`), `Ready` reported through `finishStatus`, watches rather than polling, docs in the same PR, and regenerated manifests, chart and API reference.

### Phase 0: spikes

- **Escaping the sandbox through another runner.** Done ([#857](https://github.com/hyperspike/forge-operator/issues/857), `hack/spikes/sandbox-escape.sh`): option A, a home repository for jobs and a fork for branches, with the bot a restricted user. It also found that the owner's Actions secrets reach the home repository. The plan was: On Gitea 1.27.3 and Forgejo 17.0.2, with an agent runner and an ordinary runner on the same org, have a bot with write access push a branch that adds a workflow for the ordinary runner, then one that only changes a script that existing CI runs. Record which runner takes the job and which secrets it gets. Then repeat with the bot working from a fork, as a restricted user. From a job in the main repository, also try pushing a branch with the job's automatic token and opening a PR from it as the bot. Last, run the proposed setup end to end: the job in the agent's home repository, started by `workflow_dispatch`. This decides [how agents are contained](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).
- **gitea-mcp against Forgejo v17**, tool by tool, and arm64 images for gitea-mcp and forgejo-mcp. Done ([result](software-factory-mcp.md#result-option-a)): option A, gitea-mcp on both forges. Everything an agent needs from an issue to a PR works on Forgejo 17.0.3. forgejo-mcp is amd64 only.
- **Forgejo Authorized Integrations with the cluster's ServiceAccount issuer**, on minikube and on EKS or GKE, then with a SPIRE OIDC issuer. This decides [workload identity](software-factory-workload-identity.md), and whether its API names a ServiceAccount or any issuer and subject.
- **agentgateway v1.8 in front of a Kubernetes-backend runner on minikube.** Check that job pods get no key and that Cilium allows only the forge and the gateway. Then, on Forgejo, check whether gitea-runner passes Actions OIDC to jobs, and whether agentgateway's access log can name the repository from the job's OIDC token. This checks the [agent runner](software-factory-agent-runners.md) egress design end to end before it's built, and decides how [caller identity](software-factory-agent-runners.md#later-caller-identity-at-the-gateway) works.
- **The forge's URL from inside a job.** actions/checkout uses the forge's `ROOT_URL`, which is the ingress host whenever the Forge has an ingress. Find out how that traffic leaves the job pod on minikube (hairpin through the load balancer, or in-cluster DNS), because the plain NetworkPolicy fallback depends on it. See the agent runners design.

- **Bot tokens on a Gitea the operator doesn't deploy.** Through `instance.connection` the operator holds only an admin token, and Gitea mints another user's token only over basic auth (or reverse-proxy auth). Done ([result](software-factory-bot-users.md#open-questions)) on Gitea 1.27.3 and 28.4.0: an optional admin password Secret on the connection. Only the admin's basic auth mints a token for a `Bot` on both releases, and reverse-proxy auth would trust a header anything reaching Gitea can send. The field is `adminPasswordSecretRef`; without it, such bots report `AdminPasswordRequired`. See [bot users](software-factory-bot-users.md#open-questions).

### Phase 1: identities and a safe runner

- [Bot users](software-factory-bot-users.md): `bot`, `tokens[].repositories`, `rotateAfterHours`, `gracePeriodMinutes`.
- [Agent runners](software-factory-agent-runners.md): `Runner.spec.agent` with a RuntimeClass, a deadline, egress (forge, model gateway, FQDNs, CIDRs) and the gateway URL in jobs.
- `docs/gitea/agents.md`: bots, agent runners, and an agentgateway recipe, with LiteLLM as the alternative.

Done when a workflow on an agent runner, triggered by an issue label, pushes a branch and opens a PR as a bot, can't reach anything but the forge, the gateway and the listed hosts, and can't get its code run on any other runner, or with the repository's secrets, unless a person approves it.

### Phase 2: audit, MCP and workflows

- Raise the default Gitea image to 28.x, then turn on Gitea's native audit log with `Forge.spec.audit`.
- [Forgejo audit in anvil](anvil-forgejo-audit.md).
- [`Forge.spec.mcp`](software-factory-mcp.md), shaped by the Phase 0 spike.
- [`ForgeAgent`](software-factory-agent.md), which runs each agent from a home repository and manages its forks. This is the centre of the phase: it turns the Phase 1 pieces into one object.

### Phase 3: scale and secretless identity

- [Workload identity on Forgejo](software-factory-workload-identity.md), if its spike passed.
- [Merge queue](software-factory-merge-queue.md): gitea-mq first, a controller only if it falls short.
- [Review by blast radius](software-factory-review-tiers.md): a triage bot approves low-risk PRs and routes high-risk ones to a named owner, so the queue only waits on review that matters.
- [`Forge.spec.profile: Agents`](software-factory-forge-profile.md), backed by a load test.
- Model gateway routing headers and cache metrics, in the [agent runners](software-factory-agent-runners.md#later-routing-for-self-hosted-models) design.

### Phase 4: `AgentRun`

- [`AgentRun`](software-factory-agentrun.md), started by a `ForgeAgent`, once agent-sandbox's API stops changing and users need more than a CI job.

## Cross-cutting decisions

- **Forge capabilities, not versions, in controllers.** Phase 1 adds a small capability set, built from the version the forge reports and from `isForgejo`: bot type, repo-limited tokens, admin token API, audit, Actions OIDC. Controllers check the capability, and when it's missing they report a condition instead of failing. It generalises the version check in `runner_queue.go`.
- **Fail closed.** When a forge or cluster can't enforce what the spec asks for (a repo-limited token on Gitea, FQDNs without Cilium, a RuntimeClass that doesn't exist), the controller reports why and doesn't create the object. It never creates something broader in its place.
- **Reference, don't bundle.** agentgateway, LiteLLM, llm-d, kagent, agent-sandbox and SPIRE are used through references and CRD detection, as CNPG, Valkey and Prometheus are now. The operator never deploys them.
- **No proprietary binaries in images.** Agent CLIs come from the user's runner image.
- **Small specs.** No embedded PodTemplateSpec anywhere: ToolHive cut its `MCPServer` CRD from about 9,500 lines to 651 by removing one.
