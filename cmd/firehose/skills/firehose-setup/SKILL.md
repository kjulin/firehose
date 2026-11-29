---
name: firehose-setup
description: Take a repository from nothing to a working firehose setup, step by step. Firehose is the CLI that classifies, reviews, fixes and approves merge requests. Use when the user asks to set up, install, onboard or try firehose for a repository, or types /firehose-setup. To change an existing policy or explain a result, use firehose-policy instead.
---

# Setting up firehose for a repository

Walk the user through the steps below in order, in the repository they want firehose on. Each step ends with something the user can see. Say which step you are on, and do not skip ahead.

The first four steps need nothing new from the user: no bot account, no new token, no change to the default branch. Keep it that way. Steps 5 and 6 are where real decisions and credentials come in.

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

## 5. Choose how firehose will run

Firehose performs one iteration per `firehose run`. Something has to start it for each new commit. Explain the options and let the user choose:

| Runner | How it works | Good for |
|---|---|---|
| Manual | Someone runs `firehose run <URL>` | Trying it on a few merge requests |
| Watcher | `firehose watch` on a machine polls for merge requests and runs iterations | One always-on machine, no CI changes |
| CI job | A GitHub Actions workflow or GitLab CI job runs firehose on merge request events | Teams that want it in the forge |

Run `firehose --help` to see what this version has. If `watch` is not listed, only manual runs are available yet; say so plainly rather than describing a setup that does not exist.

## 6. Set up the runner

Common to every runner, and the user's to do or approve:

1. **Merge the policy merge request.** Until then every run needs `--policy`.
2. **Decide the identity.** A personal login is fine while firehose only observes. For real approvals it needs its own: on GitLab a project or group access token with the `api` scope and at least Developer role; on GitHub a separate account with a fine-grained token (pull requests, contents and issues read and write; checks, commit statuses and actions read).
3. **Stay in observe mode first.** It is the default: firehose posts its classification, review and verdicts, but never pushes, approves or merges. Switch to `observe: false` in the operator config only when the user has seen enough runs to trust it.
4. **Opt merge requests in**, if the policy uses a label: add it to the ones firehose should handle.

Then, for a manual runner: the command is `firehose run <URL>`, run again after each push. Exit code 10 means another iteration is due, because the steward pushed a fix or the head commit changed during the run; 20 means it escalated to a human.

For a watcher: on the machine that will run it, as an account of its own, set `forge.token_command` (or the token variable) to the bot's token, then start `firehose watch <repository URL>`. It polls once a minute and runs an iteration on every merge request that is due. Keep it running with whatever the machine uses for services, for example a systemd unit; `firehose watch --once` suits a cron job. `firehose watch --help` has the details for this version.

For a CI job, follow the project README for this version.

## Finish

Tell the user what exists now (policy, fixtures, the merge request, the dry-run result and where its logs are) and what is left for them, in order. Point them to the `firehose-policy` skill for tuning the rules later.
