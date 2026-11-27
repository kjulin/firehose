# firehose

Firehose takes a merge request from opened to merged without a human, for the changes where that is safe. It classifies risk, reviews, fixes, approves and optionally merges.

## The idea: agents in the middle, plain code at both ends

Coding agents are good at the middle of a review: reading a diff, finding problems, fixing them. They are a poor place to put the two decisions that carry real risk: *how dangerous is this change* and *may it be merged*. An agent can be wrong, and it can be talked into things by the very merge request it is reading.

Firehose therefore puts a deterministic guard at each end and lets agents work only between them.

```mermaid
flowchart LR
    MR([Merge request]) --> C

    subgraph IN ["Guard in: plain code"]
        C["Classify risk<br/>rules give a tier"]
    end

    subgraph MID ["Agents"]
        R[Review] --> S["Steward<br/>fix, propose or escalate"]
        A["Approver<br/>independent judgement"]
    end

    subgraph OUT ["Guard out: plain code"]
        G{"Gate<br/>tier allows it, CI green,<br/>no open threads,<br/>same commit"}
        M([Approve and merge])
    end

    C --> R
    S -- propose --> G
    G -- pass --> A
    A -- approve --> M
    S -- fix --> P[Push a commit]
    P -. new commit, start over .-> C
    S -. escalate .-> H([Human])
    G -. fail .-> H
    A -. reject .-> H
```

**Guard in.** Rules you write map facts about the diff (paths touched, size, dependencies, migrations) to a risk tier. The same diff always gets the same tier. An agent may look at the change and raise the tier, but never lower it.

**The middle.** A reviewer posts findings. A steward with a sandboxed shell reads them together with the CI result and picks one move: fix, propose approval, or hand over to a human. An independent approver judges a proposal.

**Guard out.** The tier decides what is allowed at all: up to which tier firehose may approve, and up to which it may also merge. Before the approver is even asked, code checks that the tier permits it, CI is green, no human thread is open and the commit is still the one that was reviewed. The approval itself is sent by firehose, pinned to that commit.

What this buys:

- **Agents can only make things safer.** They can raise the tier, reject, or escalate. No agent output can lower a tier, skip the gate or grant an approval the policy does not allow.
- **The rules cannot be edited by the change they judge.** The policy is read from the target branch, and a merge request that touches it is always top tier.
- **Agents never hold the keys.** Only firehose has the forge token; it posts, pushes, approves and merges. Agents return a structured result and nothing else.
- **A mistake in the middle is bounded.** The worst a confused or manipulated agent can do is cause an unnecessary escalation, or approve a change the policy already classed as low risk.

Status: first version. GitLab and Claude Code only.

## How it works

`firehose run <merge request URL>` performs one iteration on the current head commit:

1. **Classify.** Rules written in [CEL](https://cel.dev) map facts about the diff to a risk tier. The highest tier that fires wins. An optional agent pass may raise the tier, never lower it.
2. **Review.** An agent reviews the diff and posts findings as threads.
3. **Wait for CI** on the head commit.
4. **Steward.** An agent with a sandboxed shell picks one move: fix, propose approval, or escalate.
5. **Approver.** On a proposal, a deterministic gate runs first, then an independent agent judges the change.

The iteration ends in one of these results:

| Result | Meaning | Exit code |
|---|---|---|
| `PUSHED` | The steward pushed a fix. Run again for the new commit. | 10 |
| `APPROVED`, `MERGED` | Approval stamped, and merged if the tier allows. | 0 |
| `ESCALATED` | A human is needed; the reason is on the merge request. | 20 |
| `SKIPPED` | Firehose does not apply to this merge request. | 0 |

Progress is printed one line per event, so the output doubles as a log:

```
12:04:01 firehose  group/service-a!482 @ 3f9c2ab1  "Add retry to invoice sync"
12:04:01 config    .firehose.yml from main
12:04:02 classify  rules: dependency-change (medium), default (low)
12:04:02 classify  tier medium
12:04:09 review    reviewer started (claude-code)
12:04:31 review    reading repo/internal/sync/retry.go
12:05:12 review    3 findings (1 major, 2 minor) posted
12:05:12 ci        pipeline 9917 running, waiting
12:09:40 ci        pipeline 9917 failed: unit-tests
12:09:40 steward   started (0 of 3 fix rounds used)
12:10:02 steward   $ go test ./internal/sync/...
12:11:18 steward   move: fix, 2 files changed
12:11:18 gate      paths allowed, fix round 1 of 3
12:11:20 push      a71e0d4c pushed to retry-invoice-sync
12:11:20 result    PUSHED  run again for a71e0d4c
```

## Install

Requirements: Go 1.27+, git, and [Claude Code](https://code.claude.com) on `PATH` and logged in. On Linux the steward's sandbox also needs `bubblewrap` and `socat`.

```
go install github.com/kjulin/firehose/cmd/firehose@latest
firehose doctor
```

## Quick start

1. In your repository, write a starter policy and adjust it:

   ```
   firehose init
   firehose config validate
   firehose classify --base origin/main     # try the rules on your local changes
   ```

2. Merge `.firehose.yml` to the target branch. Firehose reads the policy from the **target branch**, never from the merge request, so an author cannot change the rules they are judged by.

3. Run it on a merge request:

   ```
   export FIREHOSE_GITLAB_TOKEN=...          # or rely on an existing glab login
   firehose run https://gitlab.example.com/group/project/-/merge_requests/42
   ```

To try firehose on a repository that has no policy yet, pass your own file: `firehose run --policy ./my-policy.yml <MR URL>`. It is used instead of the target branch's policy, and prompt overrides are read relative to it.

To see what firehose would do without anyone else noticing, add `--dry-run`: nothing is written to the merge request, and the findings and verdicts are printed in the terminal instead. A dry run records no state, so each one starts from scratch.

Firehose starts in **observe mode**: it posts its classification, review and verdicts, but never pushes, approves or merges. Switch that off in the operator config once you trust it.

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
| `firehose status <MR URL>` | Show what firehose has recorded on a merge request. |
| `firehose classify` | Classify local changes. No network, no agent. |
| `firehose rules test [dir]` | Run rule fixtures from `.firehose/fixtures`. |
| `firehose config validate [file]` | Check a policy file, including every rule expression. |
| `firehose init` | Write a starter `.firehose.yml`. |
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

Rules fail safe: if no rule fires, or a rule fails to evaluate, the merge request gets the top tier. A change to `.firehose.yml`, `.firehose/` or a CI definition is always top tier, and the steward may never edit those paths.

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
  token_env: FIREHOSE_GITLAB_TOKEN  # or token_command: 'pass show firehose'
limits:
  max_approve_tier: medium
  max_merge_tier: low
sandbox:
  network_allow: [proxy.golang.org, registry.npmjs.org]   # what the steward's shell may reach
  deny_read: []                     # extra paths hidden from the steward
  allow_unix_sockets: false         # see "Sandbox on Linux"
escalation_hook: 'curl -d "$FIREHOSE_REASON" https://hooks.example.com/x'
```

## Controlling one merge request

People can switch parts of firehose off for a single merge request. These can only tighten the policy.

- Labels: `firehose:off`, `firehose:no-steward`, `firehose:no-approve`, `firehose:no-merge`
- Comments, from users who can push to the project: `/firehose off`, `/firehose steward off`, `/firehose approve off`, `/firehose merge off` (and `on` to undo an earlier `off`)

An unresolved review thread opened by a person blocks approval. So does draft status, a merge conflict, and CI that is not green.

## Security model

- **Only firehose holds the forge token.** Agents get files to read and return a structured result. Firehose itself posts, commits, pushes, approves and merges.
- **Everything is pinned to a commit.** Approval and merge are sent with the expected commit, so the forge refuses them if someone pushed in between. A push is a compare-and-swap on the branch.
- **The reviewer, classifier and approver are read-only.** They have no shell, no web access and no edit tools.
- **The steward runs in Claude Code's sandbox.** It can write only inside the checkout, cannot read credential locations, and can reach only the hosts on `sandbox.network_allow`. The forge host is never allowed, so a stolen token could not be used.
- **The checkout is treated as hostile.** Project-level Claude Code configuration in the merge request (hooks, MCP servers, `CLAUDE.md`) is not loaded.
- **Nothing containing the token leaves.** Firehose refuses to post a comment or push a diff that contains the forge token, in plain or encoded form.
- **State lives on the merge request**, in comments by the firehose identity. Comments by anyone else are never read as state.
- **Agents cannot commit.** Firehose commits exactly the files it checked against the allowed paths.

For real approvals, give firehose its own identity (a GitLab project or group access token). A personal token cannot approve its own merge requests and blurs the audit trail.

### Sandbox on Linux

On hosts where AppArmor restricts unprivileged user namespaces (Ubuntu 24.04 and later by default), Claude Code's sandbox cannot start its seccomp helper, and every steward command fails. `firehose doctor` reports this. Two ways forward:

- Lift the AppArmor restriction for `bwrap` on that host. This keeps the full sandbox.
- Set `sandbox.allow_unix_sockets: true`. The file and network restrictions still apply, but sandboxed commands can connect to unix sockets on the host. Firehose hides common ones such as the Docker socket; add any others to `sandbox.deny_read`.

The classifier, reviewer and approver are not affected.

## Known limits

- GitLab only; Claude Code only. Both sit behind interfaces, with GitHub and Codex planned.
- Merge requests from forks are skipped.
- Merge conflicts are escalated; the steward does not rebase.
- On projects using merged-results pipelines or merge trains, the pipeline may not be found for the head commit. Untested.
- No watcher yet: each iteration is started by hand.

## Development

```
go test ./...
FIREHOSE_LIVE_CLAUDE=1 go test ./internal/runner/claudecode/ -run Live      # real CLI, costs a few cents
```

## License

Apache-2.0
