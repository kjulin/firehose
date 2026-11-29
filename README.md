# firehose

Firehose takes a merge request from opened to merged without a human, for the changes where that is safe. It classifies risk, reviews, fixes, approves and optionally merges.

```mermaid
flowchart LR
    C([Commit]) --> CR

    subgraph CL ["Classifier"]
        CR["Rules<br/>set the risk tier"] --> CA["Agent<br/>may raise it"]
    end

    CA --> R["Reviewer<br/>agent"] --> AR

    subgraph AP ["Approver"]
        AR["Rules<br/>is approval allowed"] --> AA["Agent<br/>is it ready to merge"]
    end

    AA -- "ready" --> M["Approve<br/>and merge"]
    AA -- "not ready" --> S["Steward<br/>agent"]
    AR -- "CI failed,<br/>open thread" --> S
    S -- "pushes a fix" --> CR
```

## How it works

`firehose run <merge request URL>` performs one iteration on the current head commit:

First it checks that it should run at all: the merge request is open and the policy on the target branch enables it. Then, always from scratch:

1. **Classify.** Rules written in [CEL](https://cel.dev) map facts about the diff to a risk tier. The highest tier that fires wins. An optional agent pass may raise the tier, never lower it.
2. **Review.** An agent reviews the diff. It posts a summary as a comment and each new finding as a thread, at most ten. The open threads are the list of open findings: a later review does not repeat them, and it closes its own earlier threads that no longer hold. After a steward fix it reviews what changed since, and raises something new elsewhere only if it is major.
3. **Wait for CI** on the head commit.
4. **Approver.** Is this commit ready to merge? A deterministic gate runs first: failed CI or an open thread from a person means no, without asking an agent. Otherwise an independent, read-only agent judges the change and the findings. If it approves, firehose approves and merges as far as the tier allows.
5. **Steward.** Only when the commit is not ready. An agent with a sandboxed shell fixes what stands in the way and firehose pushes the fix, or it says what it needs from a person.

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
5. Choose how firehose will run: for yourself, or for a team.
6. Set that up: a watcher under your own login, or a workflow or a watcher with an account of firehose's own.

A second skill, `firehose-policy`, helps tune the rules later and explains results. To do the same steps without the skills, see [Setting up by hand](docs/manual-setup.md).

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

Details are in [Watching repositories](docs/watcher.md).

## Run it for a team

Give firehose an identity of its own and let it run where everyone's merge requests are:

- **On GitHub:** a workflow in the repository runs an iteration when a pull request is opened, when commits are pushed to it, and when the opt-in label is added. See [Running from GitHub Actions](docs/github-actions.md).
- **On GitLab, or without Actions:** a watcher on a server, started with the bot's token. See [Watching repositories](docs/watcher.md).

With its own account firehose can approve and merge within the ceilings of the policy, for every author, and what it did is visible as the bot's work, not as a colleague's. Start in observe mode, and raise the ceilings one tier at a time.

## What it can and cannot do

Firehose holds a token that can approve and merge, so this is what it is built around:

- **Agents never hold the forge token.** They read files and return a structured result. Firehose itself posts, pushes, approves and merges, and only for the exact commit it looked at.
- **The rules come from the target branch.** An author cannot change the policy they are judged by, and a change to the policy or to CI always needs a person.
- **Only the steward can run code**, in a sandbox that can write to the checkout and nothing else, and cannot reach the forge.
- **It starts in observe mode.** It comments, and pushes, approves and merges nothing until you switch that off.
- **People can stop it** on any merge request with a label or a comment.

The full account is in [the security model](docs/security.md).

## Documentation

| | |
|---|---|
| [Setting up by hand](docs/manual-setup.md) | The quick start without the skill; trying a policy with `--policy` and `--dry-run` |
| [The policy](docs/policy.md) | `.firehose.yml`: tiers, rules, agents, ceilings |
| [Operator config](docs/operator-config.md) | Settings of whoever runs firehose; tokens and their permissions |
| [Watching repositories](docs/watcher.md) | `firehose watch` in detail |
| [GitHub Actions](docs/github-actions.md) | The workflow, its secrets, and what to keep when writing your own |
| [Security model](docs/security.md) | What agents can and cannot do; the sandbox |
| [Reference](docs/reference.md) | Commands, where results show, steering one merge request, logs, known limits |
| [Contributing](CONTRIBUTING.md) | Backlog and development |

## License

Apache-2.0
