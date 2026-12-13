# Design: `ForgeAgent`

Status: outline · Phase 2 of the [software factory plan](software-factory.md)

## Summary

`ForgeAgent` describes a standing agent: who it acts as, where it runs, what it runs and what starts it. Without it, an agent is spread over a bot `User`, an agent `Runner`, an Actions secret and a workflow file in every `Repo`, and nothing says that they belong together.

It relates to [`AgentRun`](software-factory-agentrun.md) as `CronJob` does to `Job`: one is the definition, the other is one execution. It doesn't need `AgentRun`, though. The first version runs each task as a CI job on an [agent runner](software-factory-agent-runners.md), so it doesn't wait for agent-sandbox.

```yaml
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: triage
  namespace: agents
spec:
  orgRef: {name: triage-agent}         # an Org used by this agent only
  userRef: {name: triage-bot}          # a User with bot: true
  token: agent                         # one of that User's tokens
  runnerRef: {name: triage}            # a Runner with spec.agent, registered to that Org
  label: agent                         # the Runner label its jobs run on
  command: ["claude", "-p"]            # the agent CLI in the runner image
  triggers:
  - issueLabel: agent
  allowedRepos:
    from: Selector                     # Same (default), All or Selector
    namespaceSelector: {matchLabels: {agents: "true"}}
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: api
  namespace: platform
spec:
  agents:                              # the opt-in
  - {name: triage, namespace: agents}
```

It replaces two planned pieces: `Repo.spec.agentWorkflows` ([agent workflows](software-factory-agent-workflows.md)) and `AgentTrigger` ([`AgentRun`](software-factory-agentrun.md)).

## Design outline

### Where things live

| Repository | Owner | What it's for | The bot's access | Actions |
|---|---|---|---|---|
| The main repository, such as `platform/api` | The team | The issue, and the PR | Read | As the team has it |
| A fork of each opted-in repository | The agent's org | The agent's branches | Write, not admin | Off |
| The home repository, `<agent org>/agent` | The agent's org | The agent's one workflow, its secrets and its run logs | None | On |

The agent's job runs in the **home repository**, not in the main repository or the fork. [The reasons](#security-keeping-the-agent-in-its-sandbox) are below.

### From label to PR

1. Someone with write access labels an issue on the main repository.
2. The forge's webhook tells the operator. The operator starts the home repository's workflow with `workflow_dispatch`, passing the repository and issue number as inputs.
3. The job runs on the agent's Runner. It clones the main repository, runs the command, and pushes a branch to the fork with the bot's token.
4. The bot opens a PR from the fork.
5. A person reads the change and approves its CI run. Who reviews it then depends on its [blast radius](software-factory-review-tiers.md): a low-risk PR is approved by the triage bot and merged by the queue, and a high-risk one waits for a named owner.

### Opting in

- **`Repo.spec.agents` is the opt-in.** For each entry the operator gives the bot read access to the repository, creates the fork and adds the webhook. Nobody manages forks by hand, and they aren't `Repo` objects. `status` names each one.
- **Both sides agree.** The agent's `allowedRepos` must also admit the `Repo`'s namespace. The `Repo`'s owner decides who works on their code. The agent's owner decides who may spend its model budget and use its identity. This follows Gateway API, where a route names its listener and the listener limits which namespaces may attach.
- **Opting out** removes the webhook and the bot's access. A fork with open PRs is kept until they are closed, with a condition that says so, because the PRs can't be updated once their fork is gone.
- **Fork names.** An org can hold one fork of a repository, and two repositories can share a name. Forks are therefore named `<owner>-<repo>`.

### The agent's objects

- **One org and one Runner per agent.** Agents sharing an org would share each fork, and could overwrite each other's branches. A Runner registered to the org serves only that org's repositories.
- **It references the `User`, `Org` and `Runner`, and creates the home repository and forks.** The limits on a sandbox are often set by a different person than the one who writes the agent's command, so they stay separate objects.
- **One workflow.** The operator writes it to the home repository's default branch and sets back any change, unlike the [seeded templates](software-factory-agent-workflows.md), since nobody else has a reason to edit it. Nothing is committed to the main repository.
- **Issue text is data.** The job reads the issue through the API and hands it to the command in a file. It is never interpolated into a shell script.
- **Moving to `AgentRun`.** When `AgentRun` exists, a field selects it in place of a CI job. Identity, triggers and consent don't change.

### Conditions

| Reason | When |
|---|---|
| `UserNotBot` | `userRef` isn't a `User` with `bot: true`. |
| `RunnerNotAgent` | `runnerRef` isn't a `Runner` with `spec.agent`, so its jobs wouldn't be sandboxed. |
| `RunnerNotInOrg` | The Runner isn't registered to `orgRef`. |
| `UnsandboxedRunners` | Another runner can take the home repository's jobs: one registered to the agent's org, or to the whole forge. |
| `AgentNotAllowed` | On the `Repo`: the agent's `allowedRepos` doesn't admit its namespace. |

Each one stops the agent on the repositories it affects. None falls back to a weaker setup.

### What this costs the team

- **An approval for every push.** CI on an agent's PR waits for a person each time the bot pushes. Agents should run the tests in their own sandbox first, and not rely on CI to find their mistakes.
- **No secrets in that CI.** A check that logs in to a registry, for example, fails on an agent's PR, as it does on any fork PR.
- **Review sorted by risk, not size.** Without [review tiers](software-factory-review-tiers.md), every agent PR takes the same human review, and the queue grows faster than people can clear it.

## Security: keeping the agent in its sandbox

[Agent runners](software-factory-agent-runners.md) limit the job pod. They don't limit what the agent can make *other* runners do, and that is a way out.

This comes from reading Forgejo v17.0.2 and Gitea v1.27.3, and the Phase 0 spike ([#857](https://github.com/hyperspike/forge-operator/issues/857)) reproduced it on both. `hack/spikes/sandbox-escape.sh gitea|forgejo` runs it again. It starts the forge and two org runners in Docker, `agents` and `ordinary`, and each job writes down which runner ran it and which secrets it got. Both forges gave the same results:

| What the agent tried | Result on Gitea 1.27.3 and Forgejo 17.0.2 |
|---|---|
| Bot with write access pushes a branch that adds a workflow with `runs-on: ubuntu-latest` | Ran on `ordinary`, with the org's and the repository's secrets |
| Bot with write access pushes a branch that changes only the script existing CI runs | The bot's script ran on `ordinary`, with both secrets |
| A job in the main repository, on `agents`, pushes a branch with its automatic token | Pushed, on Gitea as well: its default permissions allow it |
| The bot opens a PR from that branch | CI ran on `ordinary` with both secrets, without approval |
| Restricted bot with read access pushes to its fork and opens a PR | The PR's run waited for approval and nothing ran |
| Option A: job in a home repository, bot token as a home secret | The home job's token couldn't push to the main repository or the fork, and the bot's token couldn't push to the main repository. The bot pushed to its fork and opened a PR, whose run waited for approval |

### Two ways out

**1. The bot's write access.**

- **A push runs the workflows in the pushed commit.** For a `push` event, the forge reads workflow files from the branch that was pushed, not from the default branch (`services/actions/notifier_helper.go` on both).
- **The workflow chooses its runner.** `runs-on` is matched against the labels of every runner that serves the repository, its owner or the instance.
- **Those jobs get secrets.** A run from within the repository gets all of the repository's and the owner's Actions secrets. Only fork PRs are excluded (`CanAccessSecrets` on Forgejo, `GetSecretsOfTask` on Gitea).

A bot with write access can therefore push a branch holding a workflow with `runs-on: ubuntu-latest`. It runs outside the sandbox, with open egress and every secret the repository can see. Protecting the workflow files isn't enough: if `main` already has a workflow that runs `make test` on every push, the bot only needs to edit the `Makefile`.

**2. The job's automatic token.** The forge gives every job a token for the repository it runs in.

- **On Forgejo it can always write**, unless the run is for a fork PR (`GetActionRepoPermission`). A workflow's `permissions` key only produces a warning.
- **On Gitea its permissions can be limited**, by the workflow, the repository or the owner. By default it can write, as the spike showed.
- **Its pushes don't start workflows** on either forge, but a PR can. The agent could push a branch to the main repository with this token, then open a PR from that branch as the bot. Both forges trust every PR that isn't from a fork (`userIsImplicitlyTrustedWithPullRequest` on Forgejo), so the branch's workflows run with secrets and without approval.

So a bot that works from a fork, but whose job runs in the main repository, still has a way out: on Forgejo always, and on Gitea unless the token's permissions are limited.

### Options

| Option | Closes the bot's access | Closes the job token | Cost |
|---|---|---|---|
| **A. Fork for branches, home repository for jobs** | Yes | Yes: the token can write only to the home repository | The operator starts the jobs, and manages forks |
| **B. Fork for branches, jobs in the main repository** | Yes | On Gitea only, with `permissions` (not tried by the spike) | The operator manages forks |
| **C. Jobs in the fork** | Yes | Yes: the token can write only to the fork | Actions must be on in the fork. The main repository's own workflows come with it, and syncing the fork overwrites the agent's workflow |
| **D. Only agent runners serve the main repository** | Egress yes, secrets no | Egress yes, secrets no | The team's own CI has to run in the sandbox too |
| **E. Protected files.** A branch rule stops changes to workflow files | New workflows only, not the scripts that CI runs | The same | Also blocks people, unless Gitea's bypass list is used |

**Decision: A.** It uses the boundary both forges already have for code they don't trust, and leaves the agent no token that can write to the main repository. The spike ran it end to end on both forges.

**The bot must be a restricted user.** Both forges then always ask for approval before they run a fork PR's workflows (`ifNeedApprovalWith` on Gitea, `userIsExplicitlyTrustedWithPullRequest` on Forgejo). An unrestricted user stops being asked once one of their PRs is merged on Gitea, or once someone chooses to always trust them on Forgejo. `User` has no field for this today, so `bot: true` sets it. A restricted user sees only what it is given, so the bot needs read access to each main repository (as a collaborator or through a team) to fork it and open PRs. With that, the spike's restricted bot forked and opened PRs on both forges.

### What remains

- **An agent's repositories aren't separated from each other.** One bot token covers every repository that opted in to the agent, so text in one repository's issue could steer it into reading another. Repositories that must not see each other need separate agents. `AgentRun`'s token per run would fix this on Forgejo.
- **The owner's secrets reach the home repository.** In the spike, the home job got the org's Actions secret. A home repository in the main repositories' org therefore gives the agent every org-level secret. Home repositories need an owner whose Actions secrets the agent may see, such as an org of their own that the agent runner serves.
- **The home repository's default branch must be protected**, so that a job can't use its automatic token to change the workflow that later jobs run.
- **Forge-wide runners take jobs from every org.** Pushes to the bot's fork start runs in the fork, too: in the spike they waited, because no runner served the bot's namespace. A forge-wide runner would run them outside the sandbox. An agent doesn't start while one exists. That rules out agents on forges that use them, so the docs have to show how to move those runners to orgs.
- **`pull_request_target` workflows** run from the base branch with secrets. One that checks out the PR's code gives the sandbox away again. The docs must warn about it.
- **Approval is a person's judgement.** The reviewer has to look at workflow and build file changes *before* approving the run, not only before merging.

## Name

`Agent` would fit the other kinds (`User`, `Org`, `Repo`, `Runner`), but kagent already has an `Agent` kind. The plan treats kagent as a partner, so one cluster may well run both, and `kubectl get agents` would be ambiguous. `ForgeAgent` avoids that and says what it belongs to.

## Open questions

- **Image per agent.** A Runner's label picks the job's image. Can a workflow's `container.image` override it on gitea-runner's Kubernetes backend? If so, the agent could carry its own `image`, and one Runner could serve agents with different tools.
- **Permissions.** A restricted bot with read access can fork and open a PR on both forges (spike). Can a Forgejo repo-limited token cover the main repositories and the forks?
- **Finding other runners.** Can the operator list every runner that could take the home repository's jobs, on both forges, including ones it didn't create?
- **Missed webhooks.** Should the operator also look for labelled issues now and then, as Ephemeral Runners poll the job queue?
- **Runs per issue.** With read access the bot can't add labels, so it can't start itself. Should there still be a limit on how often one issue can start it?
- **Instructions.** Should the prompt live in the resource, or in the repository, where changes to it are reviewed? The repository looks better, and most agent CLIs already read a file from it.
- **MicroVMs outside the cluster.** An [agent runner](software-factory-agent-runners.md) with a Kata RuntimeClass would run each job in a VM, on nodes that support virtualization. Running agents in VMs somewhere else isn't covered, and [#850](https://github.com/hyperspike/forge-operator/discussions/850) asks who needs it. The reason matters, because each one points to a different design:
  - *The nodes can't run VMs.* A node pool that can may be enough, with no new API.
  - *No agent code on the cluster at all.* This needs an external sandbox, probably as another place an [`AgentRun`](software-factory-agentrun.md) can run.
  - *More capacity than the cluster has.* A Runner in a second cluster may be enough.

  An external sandbox can't rely on this plan's egress limits, which are Kubernetes network policies. It would need its own default-deny egress, a way to reach the forge and the model gateway from outside, and a way to get the bot's token to the VM.
- **Budgets.** Limits on concurrent runs belong here. Limits on model spending belong to the gateway.

## Entry criteria

- [Bot users](software-factory-bot-users.md) and [agent runners](software-factory-agent-runners.md) have shipped.
- ~~The sandbox escape spike has picked an option.~~ A, in [#857](https://github.com/hyperspike/forge-operator/issues/857).
