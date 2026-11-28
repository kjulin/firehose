---
name: firehose-setup
description: Set up or change firehose, the CLI that classifies, reviews, fixes and approves merge requests. Use when the user wants to configure firehose for a repository, write or tune .firehose.yml or its classifier rules, set up the operator config or forge token, fix a failing `firehose doctor`, or understand why firehose gave a merge request a certain tier or result.
---

# Setting up firehose

Firehose runs one iteration on a merge request: plain-code rules set a risk tier, agents review and fix, and plain-code rules decide whether approval is allowed. Your job is to help the user write the two config files and prove they behave as intended before anything touches a real merge request.

Two files, two owners:

| File | Owner | Where |
|---|---|---|
| Policy `.firehose.yml` | The team that owns the repository | Root of the repository, read from the **target branch** |
| Operator config | Whoever runs firehose | `~/.config/firehose/config.yml` or `$FIREHOSE_CONFIG` |

The operator's limits cap whatever a policy grants.

The `firehose` binary is the source of truth. If anything here disagrees with `firehose <command> --help` or `firehose config validate`, trust the binary.

## Ground rules

- Start strict. The first policy should approve only the lowest tier and merge nothing. Loosen later, from evidence.
- Do not guess what is risky in this repository. Read it, propose, and let the user decide tiers and ceilings; those are their risk decisions, not yours.
- Never run `firehose run` without `--dry-run` unless the user asks for a real run. A real run posts comments other people see.
- Never print, log or commit the forge token.
- A policy only takes effect once it is merged to the target branch. Until then, test with `--policy <file>`.

## Steps

### 1. Check the machine

Run `firehose doctor`. Fix what fails before going on:

- `claude` missing or not logged in: the user must install and log in to Claude Code.
- `sandbox` fails on Linux with an AppArmor or user-namespace message: explain the two choices and let the user pick. Either lift the AppArmor restriction for `bwrap` (keeps the full sandbox), or set `sandbox.allow_unix_sockets: true` in the operator config (file and network limits still apply, but sandboxed commands can reach unix sockets on the host). Only the steward needs the sandbox.

### 2. Learn the repository

Find out, by reading rather than asking where you can:

- Where database migrations live.
- Where CI definitions live (`.gitlab-ci.yml` and anything it includes). If they are outside the default `ci_files` globs, set `ci_files`.
- Which paths are sensitive: authentication, authorisation, payments, billing, secrets, infrastructure and deployment, public API contracts, data deletion.
- Which paths are low risk: docs, tests, translations, generated files.
- What typical merge requests look like: `git log --stat -30` on the default branch shows sizes and hot paths.
- Existing review rules: `CODEOWNERS`, contribution docs, merge request templates.

### 3. Agree the decisions with the user

Ask only what the repository cannot tell you. Offer a recommendation with each question.

1. Which merge requests should firehose act on? Recommend opting in with a label (`enabled_when: 'labels.exists(l, l == "firehose")'`) while trying it out.
2. Which areas are high risk, and is your list from step 2 right?
3. Up to which tier may firehose approve? Recommend the lowest tier only.
4. May it also merge? Recommend no at first (`max_merge_tier: ""`).
5. May the steward push fixes, and which paths are off limits to it?
6. Who is mentioned on escalation? Default is the author.
7. Spending limits per agent call and per merge request.

### 4. Write the policy

If there is no `.firehose.yml`, run `firehose init` in the repository root and edit the result. See the policy reference below.

Writing rules:

- Every rule is evaluated and the highest tier that fires wins, so order does not matter.
- Keep a catch-all `when: 'true'` rule at the lowest tier. Without one, a merge request that matches nothing gets the top tier (fail safe).
- Give each rule a `reason` a reviewer would understand; it is shown on the merge request.
- Prefer path rules for sensitive areas and size rules as a backstop.
- You do not need rules for `.firehose.yml`, `.firehose/` or CI definitions. Those are always top tier, and the steward can never edit them.

### 5. Test the rules

1. `firehose config validate` checks structure and compiles every expression. A typo in a fact name is an error here.
2. Write fixtures in `.firehose/fixtures/`, one YAML file per case. Cover at least: a docs-only change, a typical small code change, one case per sensitive area, a migration, a dependency bump, an oversized change. Base them on real past merge requests where possible.
3. `firehose rules test` runs them.
4. `firehose classify --base origin/<default branch>` classifies the current local changes, with no network and no agent. Use `--label`, `--author`, `--draft` to simulate metadata.

### 6. Dry run on a real merge request

Ask the user for a merge request URL, then:

```
firehose run --dry-run --policy .firehose.yml <MR URL>
```

Nothing is written to the merge request. It still reads from the forge, clones the repository and calls Claude, so it costs model usage. Go through the output with the user: is the tier right, are the findings useful, is the result what they expected? Adjust and repeat.

Every run keeps logs; the path is printed on the second line. `run.log` has every event, and the `NN-<role>.jsonl` files are the full agent transcripts. Read these when a result is surprising.

### 7. Set up the operator config

Only needed once something should differ from the defaults. See the reference below. The usual order of going live:

1. **Observe mode** (the default): firehose posts its classification, review and verdicts, but never pushes, approves or merges. Let it run on real merge requests for a while.
2. **Live**: set `observe: false`. For real approvals firehose needs its own identity, on GitLab a project or group access token with the `api` scope and at least Developer role, on GitHub a separate account whose token can write pull requests, contents and issues and read checks. A personal token cannot approve its own merge requests and blurs the audit trail.
3. Raise `max_approve_tier` and `max_merge_tier` one tier at a time, in the policy and, if set, in the operator limits.

### 8. Hand over

Tell the user what you wrote, what the tests showed, and what remains for them: merging `.firehose.yml` to the target branch, creating the bot token, and adding the label to merge requests they want handled.

## Policy reference: `.firehose.yml`

Unknown keys are errors.

```yaml
enabled_when: 'labels.exists(l, l == "firehose")'   # CEL; omit to act on every merge request
tiers: [low, medium, high, critical]                # lowest to highest; this is the default

classifier:
  migrations: ['migrations/**']        # globs behind diff.migrations_changed
  rules:
    - id: auth                         # unique
      tier: high                       # one of tiers
      when: 'files.exists(f, glob(f, "src/auth/**"))'   # CEL, must return a bool
      reason: "Touches authentication"
    - { id: default, tier: low, when: 'true' }
  agent_pass: true                     # an agent may raise the tier, never lower it

agents:
  default:  { runner: claude-code }    # also: model, effort, prompt
  reviewer: { by_tier: { high: { effort: high } } }   # per-tier overrides, any role
  steward:
    max_edit_rounds: 3                 # fix commits per merge request; 0 = never push
    paths:
      allow: ['src/**', 'tests/**']    # omit to allow everything not denied
      deny:  ['migrations/**']
  approver:
    max_approve_tier: low              # highest tier firehose may approve; "" = never
    max_merge_tier: ""                 # highest tier it may also merge; "" = never
    require: { ci_green: true }

ci_files: ['.gitlab-ci.yml', 'ci/**']  # CI definitions; always top tier and protected.
                                       # Default: .gitlab-ci.yml, .gitlab/ci/**, .github/workflows/**
ci_timeout: 60m                        # how long to wait for the pipeline
budget: { per_call_usd: 5, per_mr_usd: 25 }
escalation: { mention: [author] }      # author, reviewers, or a username
```

`prompt` is a path to a file that replaces the built-in prompt for that role. It is read from the target branch, or relative to the file given with `--policy`.

### Facts for `when` and `enabled_when`

| Fact | Type | Meaning |
|---|---|---|
| `files` | list of strings | Changed paths |
| `diff.lines_added`, `diff.lines_deleted`, `diff.lines_changed`, `diff.file_count` | int | Size of the change |
| `diff.dependencies_changed` | bool | A known dependency manifest or lockfile changed |
| `diff.migrations_changed` | bool | A path under `classifier.migrations` changed |
| `diff.ci_changed` | bool | A CI definition changed |
| `author`, `target_branch` | string | Merge request metadata |
| `labels` | list of strings | Merge request labels |
| `draft` | bool | Draft status |
| `glob(path, pattern)` | function | `**`-style glob match |

Useful patterns:

```
files.exists(f, glob(f, "src/auth/**"))                        # any file in an area
files.all(f, glob(f, "docs/**") || f.endsWith(".md"))          # only docs
diff.lines_changed > 500
author in ["renovate-bot", "dependabot"]
target_branch != "main"
```

### Fixtures

```yaml
# .firehose/fixtures/auth-change.yml
name: change in auth
files:
  - src/auth/session.ts                            # short form: one modified file
  - { path: src/big.ts, added: 400, deleted: 200 }  # long form; also status, old_path
labels: [firehose]
author: someone
target_branch: main
expect:
  tier: high
  fired: [auth, default]                           # optional: rule ids that must fire
```

## Operator config reference

All keys are optional.

```yaml
observe: false                      # default true
forge:
  token_env: FIREHOSE_GITLAB_TOKEN  # default; FIREHOSE_GITHUB_TOKEN for a GitHub URL; or
  token_command: 'pass show firehose'
limits:                             # cap any repository policy
  max_approve_tier: medium
  max_merge_tier: low
sandbox:
  network_allow: [registry.npmjs.org]   # hosts the steward's shell may reach
  deny_read: []                         # extra paths hidden from the steward
  allow_unix_sockets: false
claude: { path: claude }
escalation_hook: 'curl -d "$FIREHOSE_REASON" https://hooks.example.com/x'
state_dir: ~/.local/state/firehose      # mirrors, run directories, logs
```

Without a token setting, firehose falls back to an existing `glab` login (GitLab) or `gh` login (GitHub), which is fine for dry runs and observe mode. The forge is taken from the URL: `.../-/merge_requests/N` is GitLab, `.../pull/N` is GitHub.

`sandbox.network_allow` matters as soon as the steward should run tests that download dependencies: list the package registries the project uses. The forge host is never reachable from the sandbox, whatever is listed.

## Controlling a single merge request

These can only tighten the policy:

- Labels: `firehose:off`, `firehose:no-steward`, `firehose:no-approve`, `firehose:no-merge`
- Comments from users who can push: `/firehose off`, `/firehose steward off`, `/firehose approve off`, `/firehose merge off`, and `on` to undo.

## When a result is surprising

| Result | Usual cause |
|---|---|
| `SKIPPED no .firehose.yml on <branch>` | Policy not merged yet. Use `--policy`. |
| `SKIPPED` with a label or `enabled_when` reason | The merge request does not match `enabled_when`, or carries `firehose:off`. |
| Top tier, rule `firehose-no-rule-matched` | No rule fired. Add a catch-all. |
| Top tier, rule `firehose-protected-paths` | The change touches the policy or CI definitions. Intended. |
| `ESCALATED` with "steward agent failed" | Read the steward's `.stderr` and `.jsonl` in the run's log directory; most often the sandbox. Run `firehose doctor`. |
| `OBSERVE would be ...` | Observe mode is on. Nothing was pushed, approved or merged. |

`firehose status <MR URL>` shows what firehose has recorded on a merge request.
