# Security model

- **Only firehose holds the forge token.** Agents get files to read and return a structured result. Firehose itself posts, commits, pushes, approves and merges.
- **Everything is pinned to a commit.** Approval and merge are sent with the expected commit, so the forge refuses them if someone pushed in between. A push is a compare-and-swap on the branch.
- **The classifier and approver are read-only.** They have no shell, no web access and no edit tools.
- **The reviewer is read-only with a shell for git.** It has the same read and search tools, plus a shell in Claude Code's sandbox so that it can look at the history of the branch (`git log`, `git diff`, `git show`, `git blame`). That shell has no network, and can write nowhere but the run directory. It can read what the steward can read, which means files on the machine outside the run directory, except the credential locations and `sandbox.deny_read`. The list of allowed commands is a convenience and not the boundary: Claude Code also runs its own set of read-only commands such as `cat` and `ls`, so the boundary is the sandbox. After the reviewer, firehose restores the checkout to the commit, and checks `work/` as before every agent.
- **The steward runs in Claude Code's sandbox.** It can write only inside the checkout and a build-result cache that is empty at the start of each run, cannot read credential locations, and can reach only the hosts on `sandbox.network_allow`. The forge host is never allowed, so a stolen token could not be used.
- **The checkout is treated as hostile.** Project-level Claude Code configuration in the merge request (hooks, MCP servers, `CLAUDE.md`) is not loaded.
- **Nothing containing the token leaves.** Firehose refuses to post a comment or push a diff that contains the forge token, in plain or encoded form.
- **State lives on the merge request**, in comments by the firehose identity. Comments by anyone else are never read as state.
- **Agents cannot change what firehose concluded.** The tier, the findings, the CI result and the verdicts are files firehose writes in `work/`. The steward's sandbox can write the run directory, `work/` included, so firehose does not rely on the files being unwritable: it checks each one against a checksum before reading it back, and the whole directory before every agent and after the steward. It stops if a file was changed or removed, and it deletes anything it did not write itself.
- **Agents cannot commit.** Firehose commits exactly the files it checked against the allowed paths.

For real approvals, give firehose its own identity (a GitLab project or group access token; on GitHub a separate account). A personal token cannot approve its own merge requests and blurs the audit trail.

## Sandbox on Linux

On hosts where AppArmor restricts unprivileged user namespaces (Ubuntu 24.04 and later by default), Claude Code's sandbox cannot start its seccomp helper, and every command of the steward and of the reviewer's shell fails. `firehose doctor` reports this. Two ways forward:

- Lift the AppArmor restriction for `bwrap` on that host. This keeps the full sandbox.
- Set `sandbox.allow_unix_sockets: true`. The file and network restrictions still apply, but sandboxed commands can connect to unix sockets on the host. Firehose hides common ones such as the Docker socket; add any others to `sandbox.deny_read`.

The classifier and approver are not affected.
