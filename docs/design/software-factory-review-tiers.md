# Design: review by blast radius

Status: outline · Phase 3 of the [software factory plan](software-factory.md)

## Summary

Every agent PR now waits for the same review: one person, any person, whenever they get to it. A rename and a schema migration cost the same attention, so the queue grows faster than anyone can clear it, and the reviews that matter are done by whoever is still awake.

Review should be sorted by **blast radius**, not size. A PR is put in one of three tiers by what it touches:

| Tier | Examples | Who approves |
|---|---|---|
| **Low** | Tests, docs, comments, pure renames | The triage bot. The merge queue merges it |
| **Standard** | Everything that isn't low or high | Any reviewer |
| **High** | Migrations, auth, public contracts (APIs, CRDs, protos), workflows and build files, dependencies | A named owner, routed to someone who is fresh |

The forge enforces the tiers. The operator only decides which tier a PR is in, and approves or requests a review on that basis. Nothing new is needed in either forge.

## How a PR is tiered

- **By path, from rules on the default branch.** The rules live in the repository (for example `.forge/review.yaml`) and are always read from the base branch, never from the PR. A PR can't loosen the rules that apply to itself. A PR that changes the rules is high.
- **Low means every file is low.** One file that isn't matched by a low rule makes the PR standard. One file matched by a high rule makes it high. A file no rule matches is standard, never low. This is the plan's [fail closed](software-factory.md#cross-cutting-decisions) rule applied to review.
- **A rename is only a rename with no edits.** The PR's file list (`GET /repos/{owner}/{repo}/pulls/{index}/files`) gives each file's `status`, `previous_filename`, `additions` and `deletions`. A renamed file with any changed lines is classified by its paths like any other edit.
- **Deleting a test isn't low.** Removing tests lowers what CI checks, so a deleted test file is standard.
- **Built-in high paths**, which the rules can add to but not remove: workflow files (`.gitea/workflows`, `.forgejo/workflows`, `.github/workflows`), build files CI runs (`Makefile`, `Dockerfile`, scripts the workflows call), dependency manifests and lockfiles, `CODEOWNERS`, and the rules file itself. These are the same files [an agent could use to leave its sandbox](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).
- **Size doesn't change the tier.** A 2,000-line test-only PR is low; a one-line change to a migration is high. Size can still be shown to the reviewer.

```yaml
# .forge/review.yaml, read from the default branch
low:
  - "**/*_test.go"
  - "docs/**"
  - "**/*.md"
high:
  - paths: ["db/migrations/**", "internal/store/schema/**"]
    owners: ["team:dba"]
  - paths: ["internal/auth/**", "internal/session/**"]
    owners: ["team:security"]
  - paths: ["api/**", "proto/**", "openapi.yaml"]
    owners: ["team:api"]
```

## How the forge enforces it

The tiers rest on four branch protection settings that `Repo.spec.branchProtections` already exposes, and a **triage bot**: a `User` with `bot: true` that isn't any agent's bot.

```yaml
branchProtections:
  - rule: main
    requiredApprovals: 1
    approvalsAllowlistTeams: [reviewers]
    approvalsAllowlistUsers: [triage]     # the triage bot, never an agent bot
    dismissStaleApprovals: true
    blockOnOfficialReviewRequests: true
    blockOnRejectedReviews: true
```

On every PR webhook (opened, synchronized), the operator classifies the PR and acts as the triage bot:

- **Low:** the bot approves. Its approval counts towards `requiredApprovals` because it's on the allowlist, and the merge queue merges the PR once checks pass.
- **Standard:** the bot only labels the PR. A person from the allowlist has to approve.
- **High:** the bot labels the PR and requests a review from one of the owners. An open request from an official reviewer blocks the merge, even after someone else approves, until that reviewer reviews.

Why this holds, from Gitea v1.27.3 (Forgejo's `ProtectedBranch` has the same fields; to be checked against v17.0.2):

- Only approvals from the allowlist count (`GetGrantedApprovalsCount` counts reviews with `official = true`, and `IsOfficialReviewer` checks the allowlist). An agent bot's approval counts for nothing.
- An open official review request blocks the merge (`MergeBlockedByOfficialReviewRequests`).
- A new push dismisses the bot's approval (`DismissStaleApprovals`, `services/pull/pull.go`), so a PR that was low and then gains a migration is tiered again before it can merge.
- Auto-merge goes through the same checks (`services/automerge` calls `CheckPullMergeable`). Neither the merge queue nor auto-merge can skip them.

Two settings must stay off for this to work:

- **Gitea's own `CODEOWNERS` review requests.** Gitea requests reviews from code owners on every PR, and with `blockOnOfficialReviewRequests` that would block low PRs as well. The rules file's `owners` take over that job.
- **Agent bots on the approvals allowlist.** A `ForgeAgent` reports a condition (`BotCanApprove`) and doesn't start if its bot is on any allowlist of a repository it works on.

## A fresh reviewer

The forge can't tell who is tired. What the operator can do is stop sending high PRs to people at the wrong moment:

- **One reviewer, not a team.** A high PR is requested from one owner, by rotation, not broadcast to the team where the first person online picks it up.
- **Not the requester.** The person who labelled the issue that started the agent asked for the change. They aren't requested on its high PR.
- **Within working hours.** A high PR that arrives outside the owner's hours is requested when their hours start. Until then it has no approval and can't merge. Low and standard PRs aren't held.
- **A cap per reviewer.** No one has more than a set number of open high requests. Past that, PRs wait for the next owner in the rotation.

These route reviews. They don't make anyone review well, but they stop the 11pm review from being the default.

## API sketch

```yaml
apiVersion: hyperspike.io/v1
kind: Repo
spec:
  review:
    triageUserRef: {name: triage}
    rulesPath: .forge/review.yaml
    authors: Bots        # Bots: only PRs from bot users. All: every PR
    owners:
      hours: "09:00-18:00"
      timeZone: Europe/London
      maxOpenRequests: 3
```

- **`authors: Bots` by default.** Agent PRs are the ones flooding the queue. `All` applies the tiers to people's PRs too.
- **The operator does the triage, not a workflow.** A workflow in the repository could be changed by the PRs it judges, and its job token is in reach of an agent's code on Forgejo. The classifier runs in the controller, on PR webhooks, with the same machinery as the [merge queue](software-factory-merge-queue.md).
- **Conditions:** `TriageUserNotBot`, `TriageUserNotAllowed` (the bot isn't on the approvals allowlist, so its approvals wouldn't count), `RulesInvalid` (every PR is then standard), `CodeOwnersEnabled`.

## Not changed: approving the CI run

This is a separate gate. On an agent's fork PR, the forge waits for a person to approve each CI run, because the PR's code runs on the team's runners. A test file is code that CI runs, so a low PR is low for *merging*, not for *running*. The tiers don't remove the run approval.

That approval is probably most of the queue. It could go only if agent PRs ran CI on sandboxed runners with no secrets, so that approving the run protects nothing the sandbox doesn't. That is option D in the [ForgeAgent design](software-factory-agent.md#options), and an open question below.

## Measuring it

- **PRs and time to merge per tier**, as metrics from the controller.
- **Escapes:** a low PR that is later reverted, or fixed by a PR that names it. Each one is a rule to tighten.
- **Overrides:** reviewers can move a PR up a tier with a label, never down. How often they do it shows where the rules are too loose.

## Open questions

- **Run approvals.** Can CI for agent PRs run on agent runners without secrets, so that low PRs need no person at all? Does either forge have an API to approve a run, so the operator could do it under that condition?
- **Forgejo.** Check the review and approval paths above against Forgejo v17.0.2.
- **Contracts that aren't paths.** An exported Go function, or a field removed from a JSON response, changes a contract without touching `api/`. Is path matching enough, or does the classifier need language-aware checks, such as `apidiff` for Go?
- **Large PRs.** The files API is paginated and the forge limits diff size. A PR whose file list can't be read whole is standard.
- **Where hours come from.** Per owner, per team, or from an on-call schedule the operator reads?

## Entry criteria

- [Bot users](software-factory-bot-users.md) have shipped, for the triage bot.
- The [merge queue](software-factory-merge-queue.md) exists, through gitea-mq or the controller, to merge low PRs.
