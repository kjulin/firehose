# Running from GitHub Actions

Instead of a watcher, a workflow can run one iteration when a pull request is opened, when commits are pushed to it, and when the opt-in label is added. This repository's own workflow is [`.github/workflows/firehose.yml`](../.github/workflows/firehose.yml); copy it and replace the build step with an install of a released firehose.

It needs two repository secrets: the forge token, and one of the two credentials for Claude Code.

| Secret | What |
|---|---|
| `FIREHOSE_GITHUB_TOKEN` | The token of firehose's own account. The workflow's built-in token will not do: pushes made with it do not start workflows, so a fix by the steward would not be followed by CI or by the next iteration. |
| `ANTHROPIC_API_KEY` | An Anthropic API key. Used when both credentials are set. Can carry a spending limit and is not tied to a person; the choice for a team. |
| `CLAUDE_CODE_OAUTH_TOKEN` | A token for a Claude subscription, made with `claude setup-token`. Every run then counts against that person's usage limits, and a run that reaches the limit fails. Check that your plan allows this use. |

## Public repositories: allow the event first

From 2 December 2026 GitHub blocks `pull_request_target` in every public repository that has no Actions policy allowing it. Without one, the workflow does not run. Private and internal repositories are not affected.

In the repository's settings, under **Actions**, **Policies**, add a policy with these values:

- **Enforcement:** active.
- **Target:** only the firehose workflow file, `.github/workflows/firehose.yml`. A policy without a target applies to every workflow, and would block those started by any other event.
- **Rule:** restrict events, with `pull_request_target` as the only allowed event.

The same through the API, with a token that can administer the repository:

```sh
gh api -X POST repos/OWNER/REPO/actions/policies --input - <<'JSON'
{
  "name": "Allow pull_request_target for firehose",
  "enforcement": "active",
  "conditions": { "workflow_path": { "include": [".github/workflows/firehose.yml"], "exclude": [] } },
  "rules": [ { "type": "restrict_action_events", "parameters": { "allowed_events": ["pull_request_target"] } } ]
}
JSON
```

## The workflow

What matters in the workflow, if you write your own:

- **Use `pull_request_target`, not `pull_request`.** The job holds both secrets. With `pull_request` the workflow file is taken from the pull request, and its author could change it to print them. With `pull_request_target` it is always the one on the default branch. For the same reason, never check out or build the pull request's code in the job: firehose fetches it itself and only the sandboxed steward runs it.
- **Exit codes 10 and 20 are results.** Treat them as success, or a fix that was pushed and an escalation show up as a failed job.
- **Firehose does not wait for itself.** It leaves the checks of its own workflow out when it reads CI. For that to work, the workflow must have exactly one job, and the token firehose uses must be able to read workflow runs.
- **Keep firehose's run log between jobs.** One push can start several jobs: opening a pull request with the label on fires two events, and a fix by the steward fires another while the first is queued. Firehose does not run twice on a pull request it has already dealt with, but it knows from a log on the machine, and a runner starts empty. The workflow here restores `~/.local/state/firehose/runlog` from the Actions cache before the run and saves it afterwards. A `pull_request_target` job may only read the cache, so the job also declares `cache-mode: write`; without it the save is refused with a warning and nothing is kept. Without the two steps and that line every event is a full run. A cache that was evicted costs one run.
- **Let the job cache nothing else.** With `cache-mode: write`, anything the job saves is restored by later jobs that hold the secrets. The run log is safe to share: the pull request's code runs only in the steward's sandbox, which cannot write outside its own run directory, and the worst a wrong log does is skip a run. A build cache is not: switch it off (`cache: false` on `actions/setup-go` here), so that what the job runs never comes from a cache.
- **Re-run means run.** The workflow passes `--force` when the job is run again from the Actions page, so that button always starts an iteration.
- Run it or a watcher on a repository, not both: they would start iterations on the same pull request at the same time.

Not covered by these three events: a comment or review by a person, a CI job that is run again, an edited description, marking a draft ready for review, reopening, and changing the base branch. A push starts a new iteration. On a pull request that has not changed otherwise, use "Re-run jobs" on the last run of the workflow: adding the label again ends as `NOT DUE` when nothing else changed.

Pin the actions to a commit and Claude Code to a version, as the workflow here does: the job holds both secrets.

Related: [the GitHub token and its permissions](operator-config.md#github-token), [the security model](security.md).
