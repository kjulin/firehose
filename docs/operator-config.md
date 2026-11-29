# Operator config

Settings of whoever runs firehose, as opposed to the [policy](policy.md), which belongs to the repository.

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

## GitHub token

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
