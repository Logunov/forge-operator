# Design: secretless workload identity on Forgejo

Status: blocked on a Phase 0 spike · Phase 3 of the [software factory plan](software-factory.md)

## Summary

Forgejo v16's **Authorized Integrations** let a JWT from a trusted OIDC issuer act as a user, with set scopes and repositories, if its claims match rules. Registering the cluster's ServiceAccount issuer for a [bot](software-factory-bot-users.md) would let pods call Forgejo with a projected ServiceAccount token, with no token Secret at all. This mirrors how the operator already binds IRSA and GKE or Azure workload identity to the forge's own ServiceAccount.

```yaml
apiVersion: hyperspike.io/v1
kind: User
spec:
  bot: true
  workloadIdentity:
  - name: triage
    serviceAccount: {namespace: agents, name: triage}
    scopes: [write:repository, write:issue]
    repositories: [platform/api]
```

## Background

- Authorized Integrations arrived in Forgejo v16: [forgejo#12261](https://codeberg.org/forgejo/forgejo/pulls/12261), [#12299](https://codeberg.org/forgejo/forgejo/pulls/12299), [#12310](https://codeberg.org/forgejo/forgejo/pulls/12310) and [#12715](https://codeberg.org/forgejo/forgejo/pulls/12715) ([docs](https://forgejo.org/docs/latest/user/api/authorized-integrations/)). They work over the API, git over HTTP, LFS and the package registries.
- **There is no REST API for them**, only `forgejo admin user create-authorized-integration` (#824). anvil would write them through the database, as it does for `Auth` login sources.
- **The issuer must be `https`, with its `jwks_uri` on the same host.** Clusters differ here:
  - EKS and GKE publish public `https` issuers.
  - Many self-managed clusters use `https://kubernetes.default.svc`. The forge pod can reach that host only with the cluster CA, and Forgejo must trust that CA.
  - minikube needs `--service-account-issuer` work.
- **Other issuers fit the same mechanism.** An Authorized Integration trusts any OIDC issuer, not just the cluster's. Two other issuers now serve agents (see [§5a of the research notes](../research_notes/Code%20factories%20for%20forge%20operator/k8s_agent_sandboxing.md#5a-spiffespire-across-the-projects-we-track-added-11-dec-2026)):
  - **SPIRE's OIDC discovery provider** issues JWT-SVIDs (`sub` is the SPIFFE ID). It serves discovery and JWKS from one `https` host.
  - **Agent Substrate's actor-JWT issuer** (`https://idp.<ns>.svc`) issues tokens with `sub=actor/<atespace>/<name>` and caller-chosen audiences.

  The Claude and OpenAI APIs accept JWT-SVIDs as well. One SPIFFE identity per agent could therefore reach both the forge and the model with no stored secret.
- **Gitea** has nothing equivalent. Gitea 29's Actions OIDC ([#39052](https://github.com/go-gitea/gitea/pull/39052)) covers jobs, not arbitrary pods.

## Phase 0 spike

On minikube and on EKS or GKE: register the cluster issuer with the CLI, create an integration for a test user pinned to `sub=system:serviceaccount:<ns>:<sa>`, and call the API from a pod with a projected token whose audience is the forge's URL. Record what the issuer checks need: CA trust, the JWKS path and the audience. If it works only on public issuers, the feature can still ship, documented as such. Repeat the call with a JWT-SVID from SPIRE's OIDC discovery provider pinned to a SPIFFE ID. If that works, the API should name an issuer and a subject rather than only a ServiceAccount.

## Design outline, if the spike passes

- **API.** `User.spec.workloadIdentity[]`, each with a `name`, a `serviceAccount`, `scopes` and `repositories` (the same rules as repo-limited tokens). If the spike's SPIFFE pass works, add a mutually exclusive `oidc: {issuer, subject}` beside `serviceAccount`, so SPIRE and Agent Substrate identities can be used without the operator depending on either. It is allowed on bots only, and on Forgejo ≥ v16 only. On Gitea it reports `WorkloadIdentityUnsupported`.
- **Writing it.** anvil reconciles the integration rows through the database, as it does for `Auth`. That way it works without a REST API, and anvil sets back any edit made in the web UI. The operator puts the cluster issuer and the CA, if one is needed, into the anvil-visible config.
- **Pods.** The docs show a projected `serviceAccountToken` volume with `audience: <forge ROOT_URL>`. Agent runners could mount one per job through the pod template. That would replace the Actions secret for runners on Forgejo, but job pods all share the Runner's ServiceAccount. A token per repository would need a ServiceAccount per Runner and a Runner per repository. Decide after the spike.
- **The operator's own admin access** could use the same mechanism (#776).
