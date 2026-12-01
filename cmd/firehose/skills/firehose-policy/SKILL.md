---
name: firehose-policy
description: Write, test or change the configuration of firehose, the CLI that classifies, reviews, fixes and approves merge requests. Use when the user wants to write or tune .firehose.yml or its classifier rules, add rule fixtures, change the operator config, or understand why firehose gave a merge request a certain tier or result. For a first-time setup of a repository, use firehose-setup instead.
---

# Writing a firehose policy

Firehose runs one iteration on a merge request: plain-code rules set a risk tier, agents review and fix, and plain-code rules decide whether approval is allowed. Your job is to help the user write a policy and prove it behaves as intended before it touches a real merge request.

Two files, two owners:

| File | Owner | Where |
|---|---|---|
| Policy `.firehose.yml` | The team that owns the repository | Root of the repository, read from the **target branch** |
| Operator config | Whoever runs firehose | `~/.config/firehose/config.yml` or `$FIREHOSE_CONFIG` |

The operator's limits cap whatever a policy grants.

The `firehose` binary is the source of truth. If anything here disagrees with `firehose <command> --help` or `firehose config validate`, trust the binary.

## Ground rules

- Start strict. The first policy should use the conservative bootstrap (step 2): approve only the lowest tier and merge nothing. Loosen later, from evidence.
- Do not guess what is risky in this repository. Read it, propose, and let the user decide tiers and ceilings; those are their risk decisions, not yours.
- Never run `firehose run` without `--dry-run` unless the user asks for a real run. A real run posts comments other people see.
- Never print, log or commit the forge token.
- A policy only takes effect once it is merged to the target branch. Until then, test with `--policy <file>`.

## Steps

### 1. Learn the repository

Find out, by reading rather than asking where you can:

- Where database migrations live.
- Where CI definitions live (`.gitlab-ci.yml` or `.github/workflows`, and anything they include). If they are outside the default `ci_files` globs, set `ci_files`.
- Which paths a person must always decide on: authentication, authorisation, payments, billing, secrets, infrastructure and deployment, data deletion. These become the `critical` tier.
- Which paths firehose must never merge on its own: database migrations, public API contracts. These become the `high` tier.
- Which paths are low risk: docs, tests, translations, generated files.
- What typical merge requests look like: `git log --stat -30` on the default branch shows sizes and hot paths.
- Existing review rules: `CODEOWNERS`, contribution docs, merge request templates.

### 2. Agree the decisions with the user

Two decisions shape the policy. Ask for both.

**The risk paths.** Show the two lists from step 1 and let the user correct them:

- `critical`: a person always decides. No bootstrap approves this tier.
- `high`: firehose never merges it. Only the aggressive bootstrap approves it.

Of the rest, everything that is not documentation or tests is `medium`; documentation and tests are `low`.

**The bootstrap.** How much firehose does on its own is three numbers. Offer these mixes:

| Bootstrap | Fix rounds (`max_edit_rounds`) | Approves up to (`max_approve_tier`) | Merges up to (`max_merge_tier`) |
|---|---|---|---|
| Conservative | 1 | `low` | never (`""`) |
| Balanced | 2 | `medium` | `low` |
| Aggressive | 3 | `high` | `medium` |

Recommend conservative for a first policy. Use the same names when the user later wants firehose to do more or less: moving between bootstraps changes these three values and nothing else.

The rest has defaults. State them, and change one only if the user wants to:

- Which merge requests firehose acts on: those with the `firehose` label (`enabled_when: 'labels.exists(l, l == "firehose")'`).
- Who is mentioned when a person is needed: the author.
- Spending limits: 5 USD per agent call, 25 USD per run.
- Paths the steward may not edit: database migrations (denied in the starter), plus the policy and CI definitions, which it can never edit. Set `agents.steward.paths` if the user names more.

### 3. Write the policy

If there is no `.firehose.yml`, run `firehose init` in the repository root and edit the result. See the policy reference below.

Writing rules:

- Every rule is evaluated and the highest tier that fires wins, so order does not matter.
- Keep a catch-all `when: 'true'` rule at the lowest tier. Without one, a merge request that matches nothing gets the top tier (fail safe).
- Give each rule a `reason` a reviewer would understand; it is shown on the merge request.
- Prefer path rules for sensitive areas and size rules as a backstop.
- You do not need rules for `.firehose.yml`, `.firehose/` or CI definitions. Those are always top tier, and the steward can never edit them.

### 4. Test the rules

1. `firehose config validate` checks structure and compiles every expression. A typo in a fact name is an error here.
2. Write fixtures in `.firehose/fixtures/`, one YAML file per case. Cover at least: a docs-only change, a typical small code change, one case per sensitive area, a migration, a dependency bump, an oversized change. Base them on real past merge requests where possible.
3. `firehose rules test` runs them.
4. `firehose classify --base origin/<default branch>` classifies the current local changes, with no network and no agent. Use `--label`, `--author`, `--draft` to simulate metadata.

### 5. Try it on a real merge request

```
firehose run --dry-run --policy .firehose.yml <MR URL>
```

Nothing is written to the merge request. It still reads from the forge, clones the repository and calls Claude, so it costs model usage. With `--dry-run --policy`, a false `enabled_when` does not skip the run; the output says a real run would have skipped. Go through the output with the user: is the tier right, are the findings useful, is the result what they expected? Adjust and repeat.

Every run keeps logs; the path is printed at the start. `run.log` has every event, and the `NN-<role>.jsonl` files are the full agent transcripts. Read these when a result is surprising.

## Policy reference: `.firehose.yml`

Unknown keys are errors.

```yaml
enabled_when: 'labels.exists(l, l == "firehose")'   # CEL; omit to act on every merge request
tiers: [low, medium, high, critical]                # lowest to highest; this is the default

classifier:
  migrations: ['migrations/**']        # globs behind diff.migrations_changed
  rules:
    - id: auth                         # unique
      tier: critical                   # one of tiers
      when: 'files.exists(f, glob(f, "src/auth/**"))'   # CEL, must return a bool
      reason: "Touches authentication"
    - { id: default, tier: low, when: 'true' }
  agent_pass: true                     # an agent may raise the tier, never lower it

agents:
  default:  { runner: claude-code }    # also: model, effort, prompt
  reviewer: { by_tier: { high: { effort: high } } }   # per-tier overrides, any role
  steward:
    max_edit_rounds: 1                 # fix commits per merge request; 0 = never push; default 3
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
budget: { per_call_usd: 5, per_run_usd: 25 }
escalation: { mention: [author] }      # author, reviewers, or a username
```

`prompt` is a path to a file that replaces the built-in prompt for that role. It is read from the target branch, or relative to the file given with `--policy`. The agent's inputs are the files in `work/` (`work/mr.json`, `work/review.json` and so on); a prompt that still refers to the old `context/` directory stops the run with an error.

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
  tier: critical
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

Without a token setting, firehose falls back to an existing `glab` login (GitLab) or `gh` login (GitHub), and then to the HTTPS password git's credential helper holds for the forge host. That is fine for dry runs and observe mode. The forge is taken from the URL: `.../-/merge_requests/N` is GitLab, `.../pull/N` is GitHub.

`sandbox.network_allow` matters as soon as the steward should run tests that download dependencies: list the package registries the project uses. The forge host is never reachable from the sandbox, whatever is listed.

Going live, in order:

1. **Observe mode** (the default): firehose posts its classification, review and verdicts, but never pushes, approves or merges. Let it run on real merge requests for a while.
2. **Live**: set `observe: false`. For real approvals firehose needs its own identity: on GitLab a project or group access token with the `api` scope and at least Developer role, on GitHub a separate account whose token can write pull requests, contents and issues and read checks. A personal token cannot approve its own merge requests and blurs the audit trail.
3. Move up one bootstrap at a time (step 2), in the policy and, if set, in the operator limits.

## Controlling a single merge request

These can only tighten the policy:

- Labels: `firehose:no-steward`, `firehose:no-approve`, `firehose:no-merge`. To stop firehose on one merge request altogether, make `enabled_when` false for it: remove the opt-in label, or give the policy an opt-out such as `!labels.exists(l, l == "firehose:off")`.
- Labels are the only switches; there are no comment commands. A label must exist in the project before anyone can set it.

## When a result is surprising

| Result | Usual cause |
|---|---|
| `SKIPPED no .firehose.yml on <branch>` | Policy not merged yet. Use `--policy`. |
| `SKIPPED` with a label or `enabled_when` reason | The merge request does not match `enabled_when`. |
| `no forge token` | No token variable, no `glab` or `gh` login, and no HTTPS credential in git (typical with SSH remotes). Set `FIREHOSE_GITLAB_TOKEN` or `FIREHOSE_GITHUB_TOKEN`. |
| Top tier, rule `firehose-no-rule-matched` | No rule fired. Add a catch-all. |
| Top tier, rule `firehose-protected-paths` | The change touches the policy or CI definitions. Intended. |
| `ESCALATED` with "steward agent failed" | Read the steward's `.stderr` and `.jsonl` in the run's log directory; most often the sandbox. Run `firehose doctor`. |
| `OBSERVE would be ...` | Observe mode is on. Nothing was pushed, approved or merged. |

`NOT DUE` is not a result of an iteration: firehose has already dealt with the merge request as it is now and did not run. `firehose run --force` runs regardless.
