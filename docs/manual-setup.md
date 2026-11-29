# Setting up by hand

The quick start in the [README](../README.md) uses the `firehose-setup` skill. These are the same steps without it.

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

Next: [the policy](policy.md), then [run it for yourself or for a team](../README.md#run-it-for-yourself).
