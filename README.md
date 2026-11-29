# firehose

Firehose takes a merge request from opened to merged without a human, for the changes where that is safe. It classifies risk, reviews, fixes, approves and optionally merges.

```mermaid
flowchart LR
    C([Commit]) --> CR

    subgraph CL ["Classifier"]
        CR["Rules<br/>set the risk tier"] --> CA["Agent<br/>may raise it"]
    end

    CA --> R["Reviewer<br/>agent"] --> S["Steward<br/>agent"] --> AR

    subgraph AP ["Approver"]
        AR["Rules<br/>is approval allowed"] --> AA["Agent<br/>may still say no"]
    end
```

## How it works

`firehose run <merge request URL>` performs one iteration on the current head commit:

1. **Classify.** Rules written in [CEL](https://cel.dev) map facts about the diff to a risk tier. The highest tier that fires wins. An optional agent pass may raise the tier, never lower it.
2. **Review.** An agent reviews the diff and posts findings as threads. After a push it checks its earlier findings and what changed since, and raises something new elsewhere only if it is major.
3. **Wait for CI** on the head commit.
4. **Steward.** An agent with a sandboxed shell picks one move: fix, propose approval, or escalate. It must fix critical and major findings; it may propose with minor findings and nits listed as open.
5. **Approver.** On a proposal, a deterministic gate runs first, then an independent agent judges the change.

The iteration ends in one of these results:

| Result | Meaning | Exit code |
|---|---|---|
| `PUSHED` | The steward pushed a fix. Run again for the new commit. | 10 |
| `APPROVED`, `MERGED` | Approval stamped, and merged if the tier allows. | 0 |
| `ESCALATED` | A human is needed; the reason is on the merge request. | 20 |
| `SKIPPED` | Firehose does not apply to this merge request. | 0 |
| `SUPERSEDED` | The head commit changed while the iteration ran, or just before it. Nothing was pushed, approved or merged. Run again for the new commit. | 10 |


## Install

Requirements: git, and [Claude Code](https://code.claude.com) on `PATH` and logged in. On Linux the steward's sandbox also needs `bubblewrap` and `socat`. Firehose runs on Linux and macOS.

```
curl -fsSL https://raw.githubusercontent.com/kjulin/firehose/main/install.sh | sh
firehose doctor
```

This downloads the binary of the latest release, verifies its checksum and puts it in `~/.local/bin`. Set `FIREHOSE_INSTALL_DIR` for another place, or `FIREHOSE_VERSION=v0.1.0` for a specific release.

With Go 1.27 or later you can also build it yourself: `go install github.com/kjulin/firehose/cmd/firehose@latest`.

## Quick start

The quickest way is to let Claude Code set it up with you. Install the skills, then open Claude Code in your repository and type `/firehose-setup`:

```
firehose skill install
```

It walks through these steps, and the first four need no new token or account, only the login you already use for the repository:

1. Check the machine (`firehose doctor`).
2. Write a policy for the repository and test its rules.
3. Open a merge request with the policy.
4. Dry-run firehose on that merge request. It writes nothing; expect the top tier and an escalation, because a change to the policy is always for a human.
5. Choose how firehose will run.
6. Set that up, with firehose's own identity.

A second skill, `firehose-policy`, helps tune the rules later and explains results. To do it by hand:

1. In your repository, write a starter policy and adjust it:

   ```
   firehose init
   firehose config validate
   firehose classify --base origin/main     # try the rules on your local changes
   ```

2. Merge `.firehose.yml` to the target branch. Firehose reads the policy from the **target branch**, never from the merge request, so an author cannot change the rules they are judged by.

3. Run it on a merge request:

   ```
   export FIREHOSE_GITLAB_TOKEN=...          # or rely on a glab login or git's HTTPS credential
   firehose run https://gitlab.example.com/group/project/-/merge_requests/42
   ```

   On GitHub, give it the pull request URL. This page says "merge request" for both.

   ```
   export FIREHOSE_GITHUB_TOKEN=...          # or rely on a gh login or git's HTTPS credential
   firehose run https://github.com/owner/repo/pull/42
   ```

To try firehose on a repository that has no policy yet, pass your own file: `firehose run --policy ./my-policy.yml <MR URL>`. It is used instead of the target branch's policy, and prompt overrides are read relative to it.

To see what firehose would do without anyone else noticing, add `--dry-run`: nothing is written to the merge request, and the findings and verdicts are printed in the terminal instead. A dry run records no state, so each one starts from scratch. Together with `--policy` it also runs on a merge request that `enabled_when` would exclude, and says so.

Firehose starts in **observe mode**: it posts its classification, review and verdicts, but never pushes, approves or merges. Switch that off in the operator config once you trust it.

## Run it for yourself

Start a watcher on your own machine, with the login you already have:

```
firehose watch https://github.com/owner/repo
```

It handles every open merge request the repository's policy enables, as you.

- **Your own merge requests** are reviewed, and the steward pushes fixes. They are not approved: a forge does not let an author approve their own merge request, so each ends with firehose saying it would approve and a person has to.
- **Other people's** are reviewed too, and approved or merged if the policy and your limits allow it. Those are then your approvals. To review only, leave firehose in observe mode, which is the default. To let the steward work but approve nothing, set `limits.max_approve_tier: none` in the operator config: a name that is not one of the policy's tiers allows nothing.

Nothing needs to be installed in the repository, and nobody else has to do anything. What it needs today, and what is planned:

- The policy must be on the target branch. A watcher cannot use a local policy file yet ([#35](https://github.com/kjulin/firehose/issues/35)); `firehose run --policy` can, for one merge request at a time.
- The steward also pushes fixes to other people's merge requests. Until that can be limited to your own ([#36](https://github.com/kjulin/firehose/issues/36)), switch it off per merge request with the `firehose:no-steward` label, or stay in observe mode.

Details are in [Watching repositories](#watching-repositories).

## Run it for a team

Give firehose an identity of its own and let it run where everyone's merge requests are:

- **On GitHub:** a workflow in the repository runs an iteration when a pull request is opened, when commits are pushed to it, and when the opt-in label is added. See [Running from GitHub Actions](#running-from-github-actions).
- **On GitLab, or without Actions:** a watcher on a server, started with the bot's token. See [Watching repositories](#watching-repositories).

With its own account firehose can approve and merge within the ceilings of the policy, for every author, and what it did is visible as the bot's work, not as a colleague's. Start in observe mode, and raise the ceilings one tier at a time.

## Watching repositories

`firehose run` performs one iteration. To have every merge request handled without starting runs by hand, leave a watcher running on one machine:

```
firehose watch https://github.com/owner/repo https://gitlab.com/group/project
```

It polls the repositories once a minute and runs an iteration on each open merge request that is due:

- firehose has not run on its head commit yet, or the last run there did not finish;
- or something a person controls has changed since the last run: a push, a comment or review thread, a label, the title or description, draft or conflict state, the target branch;
- or CI ended in a different state than the one the last run saw.

Firehose records what each run saw on the merge request itself, so a restarted watcher does not start over. A merge to the target branch alone does not make the other merge requests due.

| Setting | Flag | Operator config | Default |
|---|---|---|---|
| Repositories | arguments | `watch.repos` | none |
| Time between polls | `--interval` | `watch.interval` | `1m` |
| Iterations at once | `--parallel` | `watch.parallel` | `2` |

A run that fails is tried again after 2 and then 8 minutes, three runs in all, and then left alone until the merge request changes. Stop the watcher with Ctrl-C or SIGTERM; running iterations are stopped with it. `--once` polls a single time, runs everything that is due and exits, which suits a cron job. It exits with code 1 if listing, a check or a run failed, and 0 otherwise, whatever the results of the iterations were. The watcher keeps failed runs and skipped merge requests in memory only, so with `--once` every invocation looks again at the merge requests firehose skips and tries a failing run again, without a limit. The forge token is read once, when the watcher starts: it must stay valid for as long as the watcher runs. `-v` also prints the events of each iteration; the full logs are in the log directory either way.

The watcher holds the forge token and starts the agents, so run it under an account of its own on a machine you trust, with firehose's own forge identity.

## Running from GitHub Actions

Instead of a watcher, a workflow can run one iteration when a pull request is opened, when commits are pushed to it, and when the opt-in label is added. This repository's own workflow is [`.github/workflows/firehose.yml`](.github/workflows/firehose.yml); copy it and replace the build step with an install of a released firehose.

It needs two repository secrets: the forge token, and one of the two credentials for Claude Code.

| Secret | What |
|---|---|
| `FIREHOSE_GITHUB_TOKEN` | The token of firehose's own account. The workflow's built-in token will not do: pushes made with it do not start workflows, so a fix by the steward would not be followed by CI or by the next iteration. |
| `ANTHROPIC_API_KEY` | An Anthropic API key. Used when both credentials are set. Can carry a spending limit and is not tied to a person; the choice for a team. |
| `CLAUDE_CODE_OAUTH_TOKEN` | A token for a Claude subscription, made with `claude setup-token`. Every run then counts against that person's usage limits, and a run that reaches the limit fails. Check that your plan allows this use. |

What matters in the workflow, if you write your own:

- **Use `pull_request_target`, not `pull_request`.** The job holds both secrets. With `pull_request` the workflow file is taken from the pull request, and its author could change it to print them. With `pull_request_target` it is always the one on the default branch. For the same reason, never check out or build the pull request's code in the job: firehose fetches it itself and only the sandboxed steward runs it.
- **Exit codes 10 and 20 are results.** Treat them as success, or a fix that was pushed and an escalation show up as a failed job.
- **Firehose does not wait for itself.** It leaves the checks of its own workflow out when it reads CI. For that to work, the workflow must have exactly one job, and the token firehose uses must be able to read workflow runs.
- Run it or a watcher on a repository, not both: they would start iterations on the same pull request at the same time.

Not covered by these three events: a comment or review by a person, a CI job that is run again, an edited description, marking a draft ready for review, reopening, and changing the base branch. A push, or removing and adding the label, starts a new iteration.

Pin the actions to a commit and Claude Code to a version, as the workflow here does: the job holds both secrets.

## Where to see it on the merge request

- **In the checks of the commit** (GitHub only, for now): a line named `firehose` shows the current stage while an iteration runs, and the outcome afterwards. When a person is needed, after an escalation or in observe mode, the line stays pending and says "waiting for a person". Firehose leaves its own line out when it reads CI. When firehose runs as a GitHub Actions job on a pull request of the same repository, it also leaves out the check of its own workflow run, and those of other runs of that workflow file started by `pull_request_target`, so that it does not wait for itself. The workflow that runs firehose must have no other job: firehose cannot tell a sibling job from its own, and stops with an error instead of ignoring it.
- **In one comment per commit:** the result, the reason and a line of facts, with the details folded.
- **In review threads:** one per finding.

## Logs

Every run keeps its logs in `~/.local/state/firehose/logs/<project>_<MR number>/<start time>/` (under `state_dir` if you set one). The path is printed at the start of the run.

| File | Content |
|---|---|
| `run.log` | Every event of the run, always at `-v` detail, whatever the terminal showed. Errors too. |
| `01-classifier.jsonl`, `02-reviewer.jsonl`, ... | The full Claude Code transcript of each agent call, in order. |
| `*.cmd` | The exact Claude Code command line of that call, including sandbox settings. |
| `*.stderr` | What Claude Code wrote to stderr. |

Logs are never deleted automatically, and the steward's sandbox cannot read them.

## Commands

| Command | Purpose |
|---|---|
| `firehose run <MR URL>` | One iteration on a merge request. `-v` shows agent reasoning, `-q` only the result, `--log-format json` for machines. |
| `firehose watch [repository URL...]` | Poll repositories and run an iteration on every merge request that is due. |
| `firehose status <MR URL>` | Show what firehose has recorded on a merge request. |
| `firehose classify` | Classify local changes. No network, no agent. |
| `firehose rules test [dir]` | Run rule fixtures from `.firehose/fixtures`. |
| `firehose config validate [file]` | Check a policy file, including every rule expression. |
| `firehose init` | Write a starter `.firehose.yml`. |
| `firehose skill install` | Install the Claude Code skills `firehose-setup` and `firehose-policy`. `--project` installs them into the repository instead of your user directory. |
| `firehose doctor [MR URL]` | Check git, Claude Code, the sandbox and, with a URL, the forge token. |

## Policy: `.firehose.yml`

`firehose init` writes a commented starter file. The main parts:

```yaml
enabled_when: 'labels.exists(l, l == "firehose")'
tiers: [low, medium, high, critical]

classifier:
  migrations: ['migrations/**']
  rules:
    - { id: migration, tier: high, when: 'diff.migrations_changed', reason: "Database migration" }
    - { id: deps, tier: medium, when: 'diff.dependencies_changed' }
    - { id: default, tier: low, when: 'true' }
  agent_pass: true

agents:
  default:  { runner: claude-code }
  reviewer: { by_tier: { high: { effort: high } } }
  steward:
    max_edit_rounds: 3
    paths: { deny: ['migrations/**'] }
  approver:
    max_approve_tier: medium     # highest tier firehose may approve
    max_merge_tier: low          # highest tier it may also merge

budget: { per_call_usd: 5, per_mr_usd: 25 }
escalation: { mention: [author] }
```

Facts available to rules:

| Fact | Meaning |
|---|---|
| `files` | Changed paths |
| `diff.lines_added`, `diff.lines_deleted`, `diff.lines_changed`, `diff.file_count` | Size of the change |
| `diff.dependencies_changed` | A known dependency manifest or lockfile changed |
| `diff.migrations_changed` | A path under `classifier.migrations` changed |
| `diff.ci_changed` | A CI definition changed |
| `author`, `labels`, `target_branch`, `draft` | Merge request metadata |
| `glob(path, pattern)` | Function: `**`-style glob match |

Rules fail safe: if no rule fires, or a rule fails to evaluate, the merge request gets the top tier. A change to `.firehose.yml`, `.firehose/` or a CI definition is always top tier, and the steward may never edit those paths. When a merge request changes the policy or its fixtures, firehose also validates the changed policy and runs its fixtures itself, reports the outcome, and blocks approval if they fail.

Rule fixtures let you test the policy. Put files like this in `.firehose/fixtures/`:

```yaml
name: lockfile bump
files: [package-lock.json]
expect: { tier: medium, fired: [deps] }
```

## Operator config

Optional, at `~/.config/firehose/config.yml` or `$FIREHOSE_CONFIG`. It belongs to whoever runs firehose, and its limits cap what any repository policy can grant.

```yaml
observe: false                      # default true
forge:
  token_env: FIREHOSE_GITLAB_TOKEN  # default; FIREHOSE_GITHUB_TOKEN for GitHub. Or token_command: 'pass show firehose'
  status_context: firehose          # name of firehose's line in the checks of a commit (GitHub)
  status_accounts: [firehose-bot]   # other accounts whose line of that name is firehose's, not CI; default: only the token's account
limits:
  max_approve_tier: medium
  max_merge_tier: low
sandbox:
  network_allow: [proxy.golang.org, registry.npmjs.org]   # what the steward's shell may reach
  deny_read: []                     # extra paths hidden from the steward
  allow_unix_sockets: false         # see "Sandbox on Linux"
escalation_hook: 'curl -d "$FIREHOSE_REASON" https://hooks.example.com/x'
watch:                              # for "firehose watch"
  repos: [https://github.com/owner/repo]
  interval: 1m
  parallel: 2
```

## Controlling one merge request

People can switch parts of firehose off for a single merge request. These can only tighten the policy.

- Labels: `firehose:off`, `firehose:no-steward`, `firehose:no-approve`, `firehose:no-merge`
- Comments, from users who can push to the project: `/firehose off`, `/firehose steward off`, `/firehose approve off`, `/firehose merge off` (and `on` to undo an earlier `off`)

An unresolved review thread opened by a person blocks approval. So does draft status, a merge conflict, and CI that is not green.

Immediately before it approves, firehose reads the labels, the `/firehose` comments, the review threads, draft status and conflicts again, so these also stop an approval while an iteration is running. CI is not read again, and a steward fix that is already running is still pushed.

If the forge itself refuses the approval, for example because firehose runs under the author's own account, the iteration ends as `ESCALATED` with the forge's reason.

## Security model

- **Only firehose holds the forge token.** Agents get files to read and return a structured result. Firehose itself posts, commits, pushes, approves and merges.
- **Everything is pinned to a commit.** Approval and merge are sent with the expected commit, so the forge refuses them if someone pushed in between. A push is a compare-and-swap on the branch.
- **The reviewer, classifier and approver are read-only.** They have no shell, no web access and no edit tools.
- **The steward runs in Claude Code's sandbox.** It can write only inside the checkout and a build-result cache that is empty at the start of each run, cannot read credential locations, and can reach only the hosts on `sandbox.network_allow`. The forge host is never allowed, so a stolen token could not be used.
- **The checkout is treated as hostile.** Project-level Claude Code configuration in the merge request (hooks, MCP servers, `CLAUDE.md`) is not loaded.
- **Nothing containing the token leaves.** Firehose refuses to post a comment or push a diff that contains the forge token, in plain or encoded form.
- **State lives on the merge request**, in comments by the firehose identity. Comments by anyone else are never read as state.
- **Agents cannot commit.** Firehose commits exactly the files it checked against the allowed paths.

For real approvals, give firehose its own identity (a GitLab project or group access token; on GitHub a separate account). A personal token cannot approve its own merge requests and blurs the audit trail.

### GitHub token

A fine-grained personal access token for the repository needs these repository permissions:

| Permission | Access | For |
|---|---|---|
| Pull requests | Read and write | Reading the pull request, comments and reviews; findings; approving |
| Contents | Read and write | Cloning, pushing fixes, merging |
| Issues | Read and write | The status comment |
| Checks | Read | CI state |
| Commit statuses | Read and write | CI state; firehose's own line in the checks |
| Actions | Read | Logs of failed jobs (optional). Required when firehose runs as a GitHub Actions job, to tell its own workflow's checks from CI; for `GITHUB_TOKEN`, grant `permissions: actions: read` |

For a dry run, read access to all of them is enough. A dry run under another account than the one firehose usually runs as must name that account in `forge.status_accounts` of the operator config. Otherwise the line that account left on the commit counts as CI: "waiting for a person" as CI that never finishes, "the run failed" as red CI. The same holds for any run whose token cannot write commit statuses.

A classic personal access token with the `repo` scope works as well. That is what has been tried with a bot account that is a collaborator on a repository owned by a personal account.

GitHub accepts an approval for a commit that is no longer the head, so firehose checks the head before and after approving and dismisses its approval if the head moved in between. Turn on "Dismiss stale pull request approvals when new commits are pushed" in branch protection as well.

### Sandbox on Linux

On hosts where AppArmor restricts unprivileged user namespaces (Ubuntu 24.04 and later by default), Claude Code's sandbox cannot start its seccomp helper, and every steward command fails. `firehose doctor` reports this. Two ways forward:

- Lift the AppArmor restriction for `bwrap` on that host. This keeps the full sandbox.
- Set `sandbox.allow_unix_sockets: true`. The file and network restrictions still apply, but sandboxed commands can connect to unix sockets on the host. Firehose hides common ones such as the Docker socket; add any others to `sandbox.deny_read`.

The classifier, reviewer and approver are not affected.

## Known limits

- Claude Code is the only agent runner. It sits behind an interface, with Codex planned.
- GitHub: the whole path from reading a pull request to approving and merging it has been tried against github.com, with a separate bot account. Merges use a merge commit.
- GitHub: an installation token of a GitHub App cannot be used yet, because firehose asks the API who it is.
- Merge requests from forks are skipped.
- Merge conflicts are escalated; the steward does not rebase.
- The steward cannot install dependencies that are missing on the machine: download caches such as Go's module cache are read-only in its sandbox.
- On projects using merged-results pipelines or merge trains, the pipeline may not be found for the head commit. Untested.
- The watcher polls; it does not receive events from the forge. It handles the repositories it is given, not everything a token can see.

## What is planned

The backlog is the [issue tracker](https://github.com/kjulin/firehose/issues). Changes to firehose go through pull requests that firehose itself handles, under the policy in [`.firehose.yml`](.firehose.yml).

## Development

```
go test ./...
FIREHOSE_LIVE_CLAUDE=1 go test ./internal/runner/claudecode/ -run Live      # real CLI, costs a few cents
```

## License

Apache-2.0
