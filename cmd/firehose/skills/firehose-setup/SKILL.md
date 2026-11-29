---
name: firehose-setup
description: Take a repository from nothing to a working firehose setup, step by step. Firehose is the CLI that classifies, reviews, fixes and approves merge requests. Use when the user asks to set up, install, onboard or try firehose for a repository, or types /firehose-setup. To change an existing policy or explain a result, use firehose-policy instead.
---

# Setting up firehose for a repository

Walk the user through the steps below in order, in the repository they want firehose on. Each step ends with something the user can see. Say which step you are on, and do not skip ahead.

The first four steps need nothing new from the user: no bot account, no new token, no change to the default branch. Keep it that way. Step 5 is a choice between running firehose for yourself and running it for a team; only the second needs new accounts and credentials.

Rules for the whole flow:

- Never run `firehose run` without `--dry-run` here. A real run posts comments other people see.
- Ask before anything other people can see: pushing a branch, opening a merge request.
- Never print, log or commit a forge token.
- The `firehose` binary is the source of truth. If this text disagrees with `firehose --help`, trust the binary.

"Merge request" below also means a GitHub pull request.

## 1. Check the machine

Run `firehose doctor`. Fix what fails before going on:

- `claude` missing or not logged in: the user must install and log in to Claude Code.
- `sandbox` fails on Linux with an AppArmor or user-namespace message: only the steward needs the sandbox. Explain the two choices and let the user pick. Either lift the AppArmor restriction for `bwrap` (keeps the full sandbox), or set `sandbox.allow_unix_sockets: true` in `~/.config/firehose/config.yml` (file and network limits still apply, but sandboxed commands can reach unix sockets on the host).

Check that you are in a git repository with a remote on GitLab or GitHub, and note the default branch.

## 2. Write the policy

Follow the `firehose-policy` skill, steps 1 to 4: learn the repository, agree the decisions with the user, write `.firehose.yml`, and test the rules with fixtures. If that skill is not available, run `firehose skill install` and read `firehose skill show firehose-policy`.

Done when `firehose config validate` and `firehose rules test` pass and the user agrees with the tiers.

## 3. Open a merge request with the policy

The policy only takes effect once it is on the target branch, and it should get there through review like any other change.

1. Create a branch, for example `firehose-policy`, from the default branch.
2. Commit `.firehose.yml` and `.firehose/fixtures/`. Nothing else.
3. With the user's go-ahead, push and open the merge request: `gh pr create` or `glab mr create` if one is installed and logged in. Otherwise push and give the user the link the forge prints.

In the description, say what firehose is, which merge requests it will act on, and what it may approve or merge under this policy.

## 4. Dry run on that merge request

```
firehose run --dry-run --policy .firehose.yml <URL of the policy merge request>
```

Tell the user before running: it reads the merge request, clones the repository and calls Claude, so it takes a few minutes and costs some model usage. It writes nothing to the merge request.

What to expect, and say so up front, because this merge request is a showcase and not a typical case:

- The tier is the **top tier**, from the built-in rule `firehose-protected-paths`. A change to the policy itself is always top tier. This is the safeguard that stops an author from loosening the rules they are judged by.
- If the policy has an `enabled_when` the merge request does not match, the run says a real run would skip it, and continues because this is a dry run with `--policy`.
- The reviewer reviews the policy file. The result is `ESCALATED`: a human has to approve this one.

Go through the output with the user: classification, findings, the steward's move, the gate's verdict. The log directory is printed at the start of the run.

If it fails with `no forge token`: firehose uses, in order, the token variable, a `gh` or `glab` login, and the HTTPS credential git has for the forge host. With SSH remotes and no CLI login there is nothing to reuse. Ask the user to create a token with read access to the repository and export it as `FIREHOSE_GITHUB_TOKEN` or `FIREHOSE_GITLAB_TOKEN` in their own shell. Do not ask them to paste it to you.

If the user wants a realistic result as well, run the same command on another open merge request.

## 5. Choose: for yourself, or for a team

Only go on when the dry run has worked and the user has seen its result. Then ask which of the two they want. They are different in who firehose acts as, not only in how it is started.

| | For yourself | For a team |
|---|---|---|
| Runs as | The user's own login | An account of firehose's own |
| Runs where | A watcher on the user's machine | In the repository: a GitHub Actions workflow, or a watcher on a server |
| The user's own merge requests | Reviewed, fixes pushed, never approved | Reviewed, fixed, approved and merged within the policy |
| Other people's | Reviewed, and approved only if the user lets it | The same as everyone's |
| Needs from others | Nothing | A bot account, secrets, and the team's agreement |

Many start with the first and move to the second. Say so.

Run `firehose --help` first. If `watch` is not listed, this firehose is too old for either path: upgrade it (`curl -fsSL https://raw.githubusercontent.com/kjulin/firehose/main/install.sh | sh`) before going on. If it is still not listed after that, no release has it yet: say so plainly rather than describing a setup that does not exist. Building from source (`go install github.com/kjulin/firehose/cmd/firehose@latest`) is then enough for the personal path; a workflow needs a release to install.

Both paths need the policy on the target branch, so the policy merge request from step 3 has to be merged first. That is the user's to do or to ask for. Until then, `firehose run --policy .firehose.yml <URL>` works on one merge request at a time.

## 6a. For yourself

1. Start the watcher, in a terminal the user keeps open or as a service:

   ```
   firehose watch <web address of the repository>
   ```

   It polls once a minute and runs an iteration on every open merge request that the policy enables and that is due.
2. It starts in **observe mode**: it posts its classification, review and verdicts, and pushes, approves and merges nothing. Leave it there until the user has seen enough runs.
3. Tell the user what to expect, because it acts under their name:
   - Findings on other people's merge requests appear as comments by the user. If the policy opts merge requests in by label, only labelled ones are touched; say which label.
   - With `observe: false` in `~/.config/firehose/config.yml`, the steward pushes fixes, to other people's branches as well. `firehose:no-steward` as a label on a merge request switches that off for it.
   - The user's own merge requests are never approved by firehose: a forge does not let an author approve their own. They end with "would approve; a person has to".
   - Approvals of other people's merge requests would be the user's approvals. To approve nothing, set `limits.max_approve_tier: none` in the operator config.
4. Show how to stop it (Ctrl-C) and where the log of each run is (printed at its start).

## 6b. For a team

The user needs the team's agreement for this, and three things only they can provide. Do not create accounts or tokens for them, and never ask them to paste a token to you.

1. **An identity for firehose.** On GitLab a project or group access token with the `api` scope and at least the Developer role. On GitHub a separate account that is a collaborator with write access, and a token for it: a classic token with the `repo` scope, or a fine-grained one with pull requests, contents, issues and commit statuses read and write, and checks and actions read.
2. **A credential for Claude Code**: an Anthropic API key, which can carry a spending limit and is not tied to a person, or a subscription token from `claude setup-token`, which counts against that person's limits.
3. **A place to run.**

**On GitHub: a workflow.** Read https://github.com/kjulin/firehose/blob/main/docs/github-actions.md and the workflow it links to, and write `.github/workflows/firehose.yml` for this repository from it. Keep these properties, and explain each to the user:

- The trigger is `pull_request_target`, never `pull_request`: the job holds both secrets, and the workflow must come from the default branch, not from the pull request.
- The job installs a released firehose with `install.sh` and a fixed `FIREHOSE_VERSION`, which is a release tag: `v` plus the version `firehose --version` shows here (`0.1.0` gives `v0.1.0`). A `dev` build has no release to pin, so ask the user for a tag. and Claude Code at a fixed version. It never checks out or builds the pull request's code.
- It runs `firehose run` on the pull request's address with `--config` pointing at a file the job writes, as the reference workflow does (a missing file is an error). Write `observe: true` in that file at first; the team changes it to `observe: false` when it wants firehose to act.
- Exit codes 10 and 20 count as success. The workflow has exactly one job. Runs are never cancelled.
- Actions are pinned to a commit.
- Copy these from the reference workflow unchanged: the `on:` block with the `opened`, `synchronize` and `labeled` types and its `if:` filter (label opt-in needs `labeled`; fork pull requests are skipped), `permissions: contents: read`, a concurrency group per pull request, the install of `bubblewrap` and `socat` and the AppArmor sysctl the steward's sandbox needs, and the unsetting of empty credential variables before `firehose run`.

Open a merge request with the workflow. It is a change to CI, so firehose itself will give it the top tier, and a person merges it. The secrets are `FIREHOSE_GITHUB_TOKEN` and `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`; the user adds them in the repository's settings, or with `gh secret set <NAME>` in their own terminal.

**On GitLab, or without Actions: a watcher on a server.** On a machine the team trusts, under an account of its own: install firehose and Claude Code, set `forge.token_command` in the operator config to a command that prints the bot's token, and run `firehose watch <web address of the repository>` as a service. https://github.com/kjulin/firehose/blob/main/docs/watcher.md has the details.

Either way:

- **Do not run a watcher and a workflow on the same repository.** They would start iterations on the same merge request at the same time.
- **Start in observe mode** and switch to `observe: false` when the team has seen enough runs.
- **Raise the ceilings one tier at a time.** What firehose may approve and merge is `agents.approver` in `.firehose.yml`; changing it is a policy change, which a person merges.

## After either path

- Create the switch labels in the project, with the user's agreement, so that people can stop firehose on one merge request: `firehose:off`, `firehose:no-steward`, `firehose:no-approve`, `firehose:no-merge`. A label that does not exist cannot be set, and labels are the only switches.
- If the policy opts merge requests in by label, add the label to one and watch the first run with the user.
- Exit codes of `firehose run`, for scripts: 0 approved, merged or skipped; 10 another iteration is due; 20 escalated to a person; 1 an error.

## Finish

Tell the user what exists now (policy, fixtures, the merge request, the dry-run result and where its logs are, and what was set up in step 6) and what is left for them, in order. Point them to the `firehose-policy` skill for tuning the rules later, and to https://github.com/kjulin/firehose/tree/main/docs for the reference.
