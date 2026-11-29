# The policy: `.firehose.yml`

The policy lives in the repository, on the target branch. The `firehose-policy` skill helps write and tune it (`firehose skill install`), and explains why a merge request got its tier.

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

budget: { per_call_usd: 5, per_run_usd: 25 }
escalation: { mention: [author] }
```

`budget.per_call_usd` caps one agent call. `budget.per_run_usd` caps all agent calls of one run together; a run that reaches it ends as `ESCALATED`. Nothing is carried over between runs: the number of steward fix rounds bounds how many runs a merge request gets.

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
