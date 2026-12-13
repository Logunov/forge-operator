# Design: a managed MCP server per forge

Status: proposed; the Phase 0 spike chose option A · Phase 2 of the [software factory plan](software-factory.md)

## Summary

`Forge.spec.mcp` deploys an MCP server next to the forge. Agents then reach issues, PRs and repositories through scoped tools instead of raw API calls. The server runs in stateless HTTP mode and holds no credentials of its own: each agent sends its bot token on every request, so one server serves every bot, and the forge enforces each token's scopes and repository limits.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
spec:
  mcp:
    enabled: true
    readOnly: false
    clientsFrom:
    - namespaceSelector: {matchLabels: {agents: "true"}}
```

## Background

- **gitea-mcp** v1.13.0, the official server, exposes 48 scope-tagged tools over stdio or stateless HTTP. It accepts a PAT, a per-request bearer token or OAuth 2.1 ([gitea-mcp](https://gitea.com/gitea/gitea-mcp)).
- **forgejo-mcp** is a community server. Its signed OCI images moved to `git.b4mad.industries/agentic-forges/forgejo-mcp` ([README](https://cdn.jsdelivr.net/gh/goern/forgejo-mcp@main/README.md)).
- This repo requires arm64 for every default image the operator deploys. `docker.gitea.com/gitea-mcp-server` publishes linux/amd64 and linux/arm64. forgejo-mcp publishes a single linux/amd64 image.
- ToolHive cut its `MCPServer` CRD from about 9,500 lines to 651 by dropping an embedded PodTemplateSpec ([toolhive#2015](https://github.com/stacklok/toolhive/pull/2015)).

## Phase 0 spike

The question was: run gitea-mcp against Forgejo v17, tool by tool, with a repo-limited bot token, and record which tools fail. Then check both images' platforms. The spike decides between:

- **A. gitea-mcp on both forges**, if Forgejo passes. This is the simplest: one image and one set of flags.
- **B. gitea-mcp on Gitea, forgejo-mcp on Forgejo**, chosen by `isForgejo`, with each image's flags mapped. The cost is two sets of e2e tests.
- **C. Gitea only**, with Forgejo reporting `MCPUnsupported`, if neither works well enough on Forgejo.

If neither image publishes arm64, the operator can't make it a default image. The field would then need `image` to be set explicitly.

### Result: option A

On 2026-12-13, gitea-mcp 1.13.0 (`docker.gitea.com/gitea-mcp-server:latest`) ran against `codeberg.org/forgejo/forgejo:17.0.3-rootless` (sqlite). Forgejo reports its API version as `17.0.3+gitea-1.22.0`. Every method of every tool was called over stdio with an admin token. A second pass, over stateless HTTP, used a restricted bot with a token limited to one repository.

Everything an agent needs to go from an issue to a PR works on Forgejo:

- reading and commenting on issues, and changing their labels, milestones and dependencies
- creating branches, and creating, editing and deleting files (including multi-file commits)
- commits, commit statuses, and comparing refs
- creating, updating, reviewing, merging and closing PRs, and reading their diffs
- tags, releases and release assets, wikis, labels, milestones, time tracking and notifications
- Actions secrets and variables, and dispatching, reading, cancelling and rerunning runs

These calls fail on Forgejo because Forgejo lacks the API. gitea-mcp then returns a tool error and keeps running:

| Tool | Method | Error |
|---|---|---|
| `pull_request_review_write` | `reply_comment`, `resolve_thread`, `unresolve_thread` | 405: no reply or resolve endpoints |
| `project_read`, `project_write` | all | 404: no projects API |
| `actions_run_read` | `list_workflows`, `get_workflow`, `list_jobs` | 404 |
| `actions_run_write` | `enable_workflow`, `disable_workflow` | 404 |
| `actions_run_write` | `approve_run` | refused by gitea-mcp, which needs Gitea 28 |
| `package_read` | `list_versions` | 404 |

forgejo-mcp is amd64 only, so option B couldn't be the default on arm64 anyway. **The default image is gitea-mcp on both forges.** The docs list the tools that fail on Forgejo, and `tools` could hide them later if agents trip over them.

Other findings:

- **Repo-limited tokens work.** A restricted bot with a `write:issue`, `write:repository` token limited to one repository goes from an issue to a PR through gitea-mcp. It can't push to another repository it collaborates on, and it can't see private repositories outside the list. It can open issues and comment on public repositories outside the list. Forgejo leaves a repo-limited token read access to public repositories (`services/authz/specific_repos_reducer.go`), and read access is enough to open issues and comment.
- **Tools that need `read:user` fail with a repo-limited token**, such as `get_me` and `repo_read list_my_repos`. The token can't carry that scope, so agents name the repository instead.
- **Stateless HTTP mode uses each request's bearer token.** The server started with no token served the bot and the admin, each with their own permissions. A request without a token isn't refused, though: it runs anonymously, so it can read public repositories and nothing else, or nothing when the forge requires sign-in to view. The NetworkPolicy on `clientsFrom` decides who can send requests at all.

## Design outline

- **Spec:** `enabled`, `image` (default `docker.gitea.com/gitea-mcp-server`, pinned to a release, not `latest` as the spike ran), `replicas`, `resources`, `readOnly`, and `clientsFrom` (NetworkPolicy peers, like `networkPolicy.clientsFrom`). There is no PodTemplateSpec.
- **Objects:** a Deployment, a Service, a NetworkPolicy, and, with `spec.tls`, a cert-manager Certificate, as the forge's own Service has. They are owned by the Forge and named `<forge>-mcp`.
- **No stored token.** The server is started with no PAT. Requests without a bearer token act anonymously, so they can read only public repositories. Agents send their bot's token, from the same Actions secret their workflow already uses (see [bot users](software-factory-bot-users.md)).
- **Network.**
  - Ingress allows `clientsFrom`, plus job pods of agent Runners (`hyperspike.io/runner-job: "true"`) on this forge.
  - The MCP pods' egress goes only to the forge's pods.
  - The forge's ingress policy admits the MCP pods.
  - [Agent runners](software-factory-agent-runners.md) on this forge allow egress to the MCP Service automatically, like the forge itself.
  - Job pods get `FORGE_MCP_URL`.
- **Behind a gateway (optional, docs only).** The docs show agentgateway fronting the MCP Service, so that agents reach forge tools and third-party tools through one JWT and RBAC policy point. The operator doesn't configure agentgateway.
- **OAuth 2.1 mode** is deferred. It needs an OAuth app per client, which `OAuthApp` could provide, but no one has asked for it.
- **Config hash:** a change to `mcp` rolls the MCP Deployment, not the forge.

## Open questions

- Is stateless HTTP mode's per-request token compatible with how agent CLIs configure MCP servers? Most send a static header from their config, and the workflow templates can write it from the Actions secret.
- Should `readOnly: true` be the default? A write-capable server adds nothing a write-scoped token doesn't already allow, but read-only is the safer default for a new field.
