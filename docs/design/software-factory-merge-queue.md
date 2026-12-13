# Design: a merge queue

Status: outline · Phase 3 of the [software factory plan](software-factory.md)

## Summary

Many agent PRs into one branch cause storms of rebases and CI runs, and neither Gitea nor Forgejo has a merge queue. The plan is to **document gitea-mq first**, and to build a `MergeQueue` controller only if gitea-mq falls short.

## Step 1: gitea-mq

[gitea-mq](https://pkg.go.dev/github.com/Mic92/gitea-mq) already supports both forges. The docs add a recipe: a bot `User` for it with a token, a webhook from `Repo.spec.webhooks`, and its Deployment. The operator ships nothing for it.

Decide whether to go further by running it against the [agent-scale load test](software-factory-forge-profile.md): many concurrent bot PRs into one protected branch.

## Step 2, if needed: `MergeQueue`

- **API.** `MergeQueue` targets a `Repo` and a branch. It sets a label (default `queue`), a `batchSize` and the required statuses, defaulting to the branch protection's.
- **Loop.** For each batch, rebase onto the base, wait for the required statuses, then merge with auto-merge. Gitea 28 hardened auto-merge to check the head commit. The loop is driven by PR and status webhooks, not polling, using the job webhook machinery `Runner` already has.
- **Conflicts.** Gitea can't resolve a conflict through its API ([forum](https://forum.gitea.com/t/can-i-resolve-pr-merge-conflicts-using-only-the-gitea-api-or-web-ui/12071)). A conflicted PR is taken out of the queue, its label removed and a comment left, which the agent that opened it can act on.
- **New CRD.** It goes in `internal/crds/apply.go`'s `resourceNames`.

## Entry criteria for step 2

- gitea-mq fails the load test, or can't express something users need, such as batching or required-status sets.
- Phase 1 bots exist, so the queue acts as its own bot and its merges are attributed to it.

## Review tiers

The queue merges what the forge says is mergeable, and decides nothing about review. [Review by blast radius](software-factory-review-tiers.md) decides which PRs a person must approve. Low-risk PRs reach the queue with the triage bot's approval alone.
