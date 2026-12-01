# Watching repositories

`firehose run` performs one iteration. To have every merge request handled without starting runs by hand, leave a watcher running on one machine:

```
firehose watch https://github.com/owner/repo https://gitlab.com/group/project
```

It polls the repositories once a minute and runs an iteration on each open merge request that is due:

- firehose has no finished run on its head commit yet;
- or something a person controls has changed since the last run: a push, a comment or review thread, a label, the title or description, draft or conflict state, the target branch;
- or CI ended in a different state than the one the last run saw.

Firehose keeps a log of finished runs in `runlog/` under the state directory, so a restarted watcher does not start over. A watcher that moves to another machine without that directory runs once more on every open merge request. A merge to the target branch alone does not make the other merge requests due.

| Setting | Flag | Operator config | Default |
|---|---|---|---|
| Repositories | arguments | `watch.repos` | none |
| Time between polls | `--interval` | `watch.interval` | `1m` |
| Iterations at once | `--parallel` | `watch.parallel` | `2` |

A run that fails is tried again after 2 and then 8 minutes, three runs in all, and then left alone until the merge request changes. Stop the watcher with Ctrl-C or SIGTERM; running iterations are stopped with it. `--once` polls a single time, runs everything that is due and exits, which suits a cron job. It exits with code 1 if listing, a check or a run failed, and 0 otherwise, whatever the results of the iterations were. The watcher keeps failed runs and skipped merge requests in memory only, so with `--once` every invocation looks again at the merge requests firehose skips and tries a failing run again, without a limit. The forge token is read once, when the watcher starts: it must stay valid for as long as the watcher runs. `-v` also prints the events of each iteration; the full logs are in the log directory either way.

The watcher holds the forge token and starts the agents, so run it under an account of its own on a machine you trust, with firehose's own forge identity.

Related: [operator config](operator-config.md), [where results show and how to steer one merge request](reference.md).
