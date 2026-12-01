# Reference

## Commands

| Command | Purpose |
|---|---|
| `firehose run <MR URL>` | One iteration on a merge request, unless firehose has already dealt with it as it is now. `--force` runs regardless. `-v` shows agent reasoning, `-q` only the result, `--log-format json` for machines. |
| `firehose watch [repository URL...]` | Poll repositories and run an iteration on every merge request that is due. |
| `firehose classify` | Classify local changes. No network, no agent. |
| `firehose rules test [dir]` | Run rule fixtures from `.firehose/fixtures`. |
| `firehose config validate [file]` | Check a policy file, including every rule expression. |
| `firehose init` | Write a starter `.firehose.yml`. |
| `firehose skill install` | Install the Claude Code skills `firehose-setup` and `firehose-policy`. `--project` installs them into the repository instead of your user directory. |
| `firehose doctor [MR URL]` | Check git, Claude Code, the sandbox and, with a URL, the forge token. |

## Where to see it on the merge request

- **In the checks of the commit** (GitHub only, for now): a line named `firehose` shows the current stage while an iteration runs, and the outcome afterwards. When a person is needed, after an escalation or in observe mode, the line stays pending and says "waiting for a person". Firehose leaves its own line out when it reads CI. When firehose runs as a GitHub Actions job on a pull request of the same repository, it also leaves out the check of its own workflow run, and those of other runs of that workflow file started by `pull_request_target`, so that it does not wait for itself. The workflow that runs firehose must have no other job: firehose cannot tell a sibling job from its own, and stops with an error instead of ignoring it.
- **In one comment per commit:** the result, the reason and a line of facts, with the details folded.
- **In review threads:** one per finding. A later review resolves the threads that no longer hold, as any reviewer may. That includes a thread a person opened, when the code now addresses it.
- **In one comment per commit for the review:** the reviewer's summary and how many findings are new.

## Controlling one merge request

People can switch parts of a run off for a single merge request. These can only tighten the policy.

| Label | Effect |
|---|---|
| `firehose:no-steward` | No fixes are pushed. |
| `firehose:no-approve` | Firehose does not approve. If its approver would approve, the iteration ends as `ESCALATED` and says so. |
| `firehose:no-merge` | Firehose approves but does not merge. |

Labels are the only switches. The forge decides who may set a label, and a label must exist in the project before it can be set. There are no comment commands.

To stop firehose on one merge request altogether, make the policy's `enabled_when` false for it. With a policy that opts merge requests in by label, remove that label. A policy that acts on every merge request can leave a way out, for example `enabled_when: '!labels.exists(l, l == "firehose:off")'`. `enabled_when` is evaluated at the start of a run and again before firehose pushes, approves or merges, so it also stops a run that is under way.

An iteration is always a full, fresh one: it reads nothing back from what an earlier run did. Whether one is needed at all is decided before it starts, by `firehose run` and by the watcher alike. Firehose keeps a log of the runs that finished, in `runlog/` under the state directory, and does not run again on a merge request it has already dealt with as it is now. `firehose run` then prints `NOT DUE` with the reason and exits with code 0. An iteration is due when:

- firehose has no finished run on the head commit yet;
- or something a person controls has changed since the last run: a push, a comment or review thread, a label, the title or description, draft or conflict state, the target branch;
- or CI ended in a different state than the one the last run saw.

A commit firehose has approved is not run again. `firehose run --force` runs regardless, and so does `--dry-run`.

The log is a file on the machine, one per merge request. Two machines do not share it, and a log that is lost costs one run on each open merge request and nothing else.

Firehose does not approve while a review thread opened by a person is unresolved, CI is not green, the merge request is a draft, or it has a conflict. With an unresolved thread or failed CI the approver is not asked: there is work to do, and it goes to the steward. In the other cases the approver is asked, and if it would approve, the iteration ends as `ESCALATED` and names what holds the approval back.

Immediately before it approves, firehose reads the merge request again: the labels, the review threads, draft status, conflicts and CI. So a change to any of these also stops an approval while an iteration is running. It does the same before it pushes a fix by the steward: the fix is not pushed if the head has moved, if `enabled_when` no longer holds, or if `firehose:no-steward` was set meanwhile.

If the forge itself refuses the approval, for example because firehose runs under the author's own account, the iteration ends as `ESCALATED` with the forge's reason.

## Logs

Every run keeps its logs in `~/.local/state/firehose/logs/<project>_<MR number>/<start time>/` (under `state_dir` if you set one). The path is printed at the start of the run.

| File | Content |
|---|---|
| `run.log` | Every event of the run, always at `-v` detail, whatever the terminal showed. Errors too. |
| `01-classifier.jsonl`, `02-reviewer.jsonl`, ... | The full Claude Code transcript of each agent call, in order. |
| `*.cmd` | The exact Claude Code command line of that call, including sandbox settings. |
| `*.stderr` | What Claude Code wrote to stderr. |

Logs are never deleted automatically, and the steward's sandbox cannot read them.

### The run directory

Each iteration works in a private directory that is removed afterwards. `firehose run --keep` keeps it, and so does a run that fails; its path is printed.

| In it | Content |
|---|---|
| `repo/` | The checkout of the head commit. The only place the steward can write. |
| `work/` | One file per stage, written by firehose: `mr.json`, `comments.json`, `diff.patch`, `classify.json`, `policy.json`, `review.json`, `ci.json`, `approve.json`, `fix.json`, `spend.json`. |

The stages of an iteration pass their results on through `work/`, and the agents read the same files. So the directory shows how far a run got and what each stage concluded. Firehose checks that the files are what it wrote before it reads them back, and stops the run if one was changed.

## Known limits

- Claude Code is the only agent runner. It sits behind an interface, with Codex planned.
- GitHub: the whole path from reading a pull request to approving and merging it has been tried against github.com, with a separate bot account. Merges use a merge commit.
- GitHub: an installation token of a GitHub App cannot be used yet, because firehose asks the API who it is.
- Merge requests from forks are skipped.
- Merge conflicts are escalated; the steward does not rebase.
- The steward cannot install dependencies that are missing on the machine: download caches such as Go's module cache are read-only in its sandbox.
- On projects using merged-results pipelines or merge trains, the pipeline may not be found for the head commit. Untested.
- The watcher polls; it does not receive events from the forge. It handles the repositories it is given, not everything a token can see.
