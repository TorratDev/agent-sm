<!-- Throwaway run-log check: see issue #81. -->
# agent-sm

A state machine that takes one GitHub issue to a reviewed branch. The program owns the loop:
each step returns a typed outcome, one table (`next()` in `main.go`) decides the transition, and
agents (`pi`, with models from any provider pi is configured for) only run inside single steps. Every step is declared once in the `steps`
table in `main.go`: its function, outcomes, role prompt, output schema, allow list and model.

    prepare -> plan -> investigate (one session per unit) -> execute -> check -> review -> publish

Exits: `ready`, `gave-up`, `errored`, `split`, `escalated`, `stopped`. A blocked execute goes back to plan once
(usually to widen the file list), with the executor's report; blocked again, the run gives up.
Prepare and publish also give up when the issue is already closed or another attempt's PR for it is open.

`prepare` runs the checks on the untouched base first. If they already fail, the run stops as `errored`
before any agent starts, since no fix round of an issue that may not touch that code could pass. It files
nothing, since the check has failed falsely before: run Diagnose on that run and file its bug if you agree.
A bug filed that way gets `agent-sm: fixes-base` in its body, which skips the base check; add the line to
any issue meant to repair the base. A check that never ran to an exit status (it could not start, or the
run was cancelled) is logged as `base check could not run`.
A profile's `base_checks` replaces the full list for this step; the Rust profile runs only `fmt` and `clippy`
there, since `cargo test` on the base took about 7 minutes. A base that passed is remembered by its tree and check list under `$SM_SCRATCH_ROOT/base-passed/`, so later
runs on the same base skip the check (delete that directory to force it). `serve` also gives each repository
one `CARGO_TARGET_DIR` (`$SM_SCRATCH_ROOT/repos/<repo>/cargo-target`) unless it is already set, so a new
worktree does not rebuild a Rust project from scratch.

## Usage

    go run .                                    # auto-configure and start the web UI
    go build
    agent-sm --config /trusted/go.json <repo-dir> <issue-number>
    agent-sm --config /trusted/go.json serve [--repo DIR] [issue] [addr]
    agent-sm stats [file]                       # per-state cost, models, tools used, denials
    agent-sm allow [file]                       # allow lists suggested by the stats, as SM_ALLOW_FILE JSON

Sub-issues: the page lists unblocked issues first, then blocked/non-parent issues, then parents;
bugs lead each group. An issue with GitHub sub-issues shows its progress. Selecting it queues
its open sub-issues in its place; the issue itself never runs. If all its
sub-issues are already closed, selecting it closes the issue as completed (not in service mode). A sub-issue is
skipped when GitHub lists an open issue as blocking it, when its body's explicit dependency entries
name an open issue, or when it has sub-issues of its own (select that one directly). Body dependencies
are list entries under `Dependencies` (for example `- #5`) or lines starting with `Depends on` or
`Blocked by` under `Dependencies`/`Depends on`. Parent/Epic/Related lines and contextual prose
(including Story-gate explanations) are not blockers. Native GitHub blockers are also checked
before an agent starts, including for direct CLI runs; failed lookups stop the run.
The command line still runs exactly the one issue it is given. Failed queue entries show the
recorded error, when available, rather than only an `errored` label.

Re-running an issue: a run that does not merge leaves its worktree and its `sm/issue-<n>` branch,
because for a local-only run the staged changes there are the result. Earlier attempts are
never discarded by a new run. If the branch or worktree is occupied, the next attempt uses
`sm/issue-<n>-1` and `<n>-sm-1`, then `-2`, `-3`, and so on, choosing the first available pair.
Local branches, branches on origin, existing PR heads (including closed PRs), and worktree
paths all reserve their names. Failed lookups stop the run rather than assuming a name is free.
Every attempt starts fresh from the issue's declared/configured base, not from earlier work.
The page marks previous work as kept; web attempts also retain separate logs. Publishing
refuses to overwrite a remote branch that appeared after the name was selected.

The repo's working tree must be clean; the run creates an available `sm/issue-<n>` branch. It needs
`pi` and `bwrap` (Linux) or `podman` with the `agent-sm-pi` image (Windows) on the PATH, plus `git` and `gh`, authenticated independently of the desktop
app, plus the target project's build/test tools. Checks must be configured; there is no
implicit Cargo default. `stats` and `allow` do not require a project profile.

With no arguments or config, `go run .` starts the web UI in the current Git repo. It detects the
language of each selected repo (Go from `go.mod`, Rust from `Cargo.toml`, .NET from a root `*.sln`
or `*.slnx`) and runs that language's checks, and 
Use **Browse folders** to navigate local folders and select a Git working tree, or enter its path
manually. The picker validates Git before enabling selection and resolves subfolders to their
repository root; linked worktrees are supported too. Non-Git folders and unreadable/missing paths
show an error, and nothing is initialized or uploaded. Folders belong to the computer running
agent-sm (the same PC for a local launch). Unknown languages
use a basic `git diff --check`; configure real build/test checks for meaningful verification.
You can override the detected language profile and agent in the page. The page is loopback-only and token-protected, but
choosing a repo gives the agent access to work in that repo, so only select repositories you trust.

A saved run can be resumed or replayed with `--from <state>` (and optionally `--stop-after <state>`,
`--confirm`, or `--dry-run`). A stopped or failed run leaves its branch and worktree in place;
starting a fresh run without `--from` picks the next free `sm/issue-<n>-<k>` branch and worktree.
Additional subcommands include `agent-sm revise <repo> <issue> [--run <run-id>] [--worktree <path>] [--pr <n>] [--note <text> | --note-file <path>] [--allow-scope-change]`
for targeted PR revision and `agent-sm distill <scratch-dir> [--repo <dir>] | agent-sm distill apply <scratch-dir> --proposal <file> [--approve]`
for proposing and applying validated Field Guide updates.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `SM_PUBLISH` | empty | empty: stop at a local staged branch. `pr`: commit, rebase, push, open a draft PR. `merge`: also merge it. A rebase conflict goes to a `resolve` agent (Haiku) that merges the conflicted files; the checks then rerun, and markers left or a `blocked` answer abort the rebase. |
| `SM_BASE` | `origin/main` | Branch that worktrees start from and publish rebases onto. |
| `SM_PROVIDER` | `pi` | The only runner. Any other value is rejected. |
| `SM_SANDBOX` | `bwrap` on Linux, `podman` on Windows | How agent sessions are isolated: `bwrap` or `podman`. |
| `SM_SANDBOX_IMAGE` | `agent-sm-pi` | podman image the agent runs in. |
| `SM_CONCURRENCY` | `1` | Starting value of the page's **In parallel** field: how many queued issues `serve` runs at once (1–16, across all selected repositories). Choosing another number and pressing Run changes it for the whole server; lowering it lets running jobs finish and holds new ones back. Each job gets its own `<n>-sm` worktree and branch; one issue never runs twice at once, and a queued issue that is already running waits. Session and run limits apply to each job, so the total spend can reach this many times the run limit. Stop and Ctrl-C end every running job. Profile field: `concurrency`. |
| `SM_SESSION_LIMIT` | `2` | Session limit in USD (pi reports cost per model turn). |
| `SM_RUN_LIMIT` | `20` | Run limit in USD; `0` disables it. Unknown usage prevents another step under a run limit. |
| `SM_TIMEOUT` | `60` | Minutes before an agent session and its child processes are killed. |
| `SM_MODEL_<STATE>` | `opencode-go/deepseek-v4.1-flash` for working steps; `opencode-go/glm-5.3-flash` for plan, review and diagnose | pi model per step as `provider/model`, for example `anthropic/claude-sonnet-5-5`. The catalog is `piModels` in `pi.go`. The web input wins for queued runs. |
| `SM_CHECKS` | profile (required) | Check commands, one per line. Empty checks fail configuration. |
| `SM_FMT` | profile or none | Formatter run before staging/checks; failure is explicit. Setting `SM_CHECKS` without `SM_FMT` disables the profile formatter. |
| `SM_ADD_DIRS` | none | Comma-separated directories agents may read outside the repo. |
| `SM_NOTES_DIR` | none | Operator notes added to dispatches: `all.md`, or `<role>.md` for one step. |
| `SM_FIELD_GUIDE_DIR` | none | Operator-owned Field Guide directory (must sit outside the home root and target checkout; overrides profile `field_guide_dir`). |
| `SM_TRANSCRIPTS` | `true` | Local transcript saving (`true`/`false` or `1`/`0`), on by default while runs still error. A capture failure is logged and never fails the step. |
| `SM_GHIDRA_COPY` | `none` | Legacy-profile-only Ghidra project copy. |
| `SM_EXPORT` | `~/rescue-re/export` | Legacy-profile-only export; generic runs do not inspect it. |
| `SM_PROBE_PYTHON` | `~/venvs/desmume/bin/python` | Legacy-profile-only py-desmume interpreter. Replaces the path in the role prompts and the allow list (e.g. `C:\venvs\desmume\Scripts\python.exe` on Windows). |
| `SM_EPIC` | none | Epic named in a follow-up issue. A follow-up (three failed fix rounds, or a partial delivery whose review lists remaining work the issue asked for) is filed with any publish level as a sub-issue of the issue it came from; after a partial PR it names that PR, and the PR gets a comment naming it. If filing fails, the run comments on the issue instead. A split files nothing: the issue stays open, so the run comments the breakdown on it for a person to turn into sub-issues. |
| `OPENCODE_API_KEY` | unset | OpenCode Console API key. When set, agent-sm asks Jev (`jev-1.13-free`, OpenCode's System One decision model) whether an open `follow-up` or `bug` issue already asks for the work before it files one. A confident match (≥ 0.9) gets a comment and no new issue; no key, no answer, low confidence or new work files the issue as before. Each answer is logged as a `jev-duplicate` event. |
| `SM_LINKS` | none | Comma-separated gitignored files to symlink into a worktree (serve), added to the profile's `links`. |
| `SM_STATS` | `$SM_SCRATCH_ROOT/stats.jsonl` | Where session stats are appended. |
| `SM_SCRATCH_ROOT`, `SM_SCRATCH`, `SM_EVENTS` | `~/.local/state/agent-sm` (or `$XDG_STATE_HOME/agent-sm`), `<root>/<issue>`, `<scratch>/events.jsonl` | Where run data goes. |

A failed card on the board (errored, gave up, stalled) has a **Diagnose** button. It runs an auditor session (`diagnose` step, outside the state graph; it is never run on its own) that reads the run's `events.jsonl`, `run.log`, `ctx.json` and `transcripts/` and writes `diagnosis.json`: the cause, the fix, and whether it is a `bug` or a `follow-up`. A popup shows it and offers to create that issue (labelled `bug` or `follow-up` when the label exists; a follow-up becomes a sub-issue). Filing is unavailable in service management mode.

A session that hits `SM_TIMEOUT` returns `timeout`; an observed native limit exhaustion
returns `over-budget`. Both end with `gave-up`. Unknown/missing usage is never reported as
free and stops a bounded run before its next step. Unknown CLI errors fail closed as invalid,
not as completed work. Native billing limits can be soft/provider-enforced, not exact money caps.
## Profiles and tools

Pass an explicit operator-owned JSON file; configuration is never auto-discovered in a target
branch. See [Go](examples/go.json), [.NET unit testing](examples/dotnet.json), [Rust](examples/rust.json), and
the legacy Rust/Ghidra profile (`legacy_rust_ghidra`). Copy and adapt the examples outside
the target checkout. Precedence is defaults, profile, environment, then validated web overrides.
Relative `notes_dir` and `add_dirs` paths resolve against the profile's directory. Queued runs
receive an immutable resolved snapshot, including models and limits.

Supported fields are `provider`, `models` (state to CLI model ID), `checks`, `base_checks` (what
`prepare` runs on the untouched base; default `checks`), `format`,
`required_test_reports`, `session_limit`, `run_limit`, `timeout_minutes`, `commands`,
`notes_dir`, `field_guide_dir`, `add_dirs`, `links` (gitignored repo files such as a ROM dump, symlinked from the main checkout into each worktree, or hard-linked where Windows denies symlinks; missing ones are skipped), `base`, `jira`, `management`, `transcripts`, `concurrency`, and
`legacy_rust_ghidra`. Unknown fields fail startup.
The only provider is `pi`; `"provider"` must be `"pi"`.

`checks` are trusted shell commands run deterministically in the worktree, including after a
publish rebase. They have timeout/Stop cancellation and must not mutate the checked candidate.
`format` runs before staging. `commands` separately grants agent access per role, for example
`{"execute":["dotnet build","dotnet test"]}`. Prefixes use plain command/subcommand words,
not shell expressions. They are translated to pi's tool list;
granting `dotnet test` does not grant every `dotnet` command. Program-owned GitHub/history
mutations stay outside worker command profiles. Permission lists are not an OS sandbox:
execute untrusted repositories/tests in a disposable, appropriately isolated environment.

The .NET example is for the reference project's .NET 10 Microsoft.Testing.Platform runner
and its UnitTest project's installed TRX extension, not a universal .NET invocation. It does
not cover IntegrationTest, which needs its own infrastructure and reporting configuration.
`SM_CHECK_RESULTS` is a fresh directory for every check pass; required TRX report globs are
relative to it. Missing reports, zero executed tests, failed tests, or skipped required tests
fail validation. Enable equivalent evidence for every additional required test suite.
`SM_SCRATCH` is also available to check commands. SDKs, feeds, Docker, and packages remain
the target project's prerequisites; agent-sm does not install them.

Generic roles read the target's applicable instructions; use shared `AGENTS.md` and explicit
role notes for portable guidance.
Do not pass app configuration as an agent-sm profile. Old rescue-specific prompts are selected only by `legacy_rust_ghidra`.

Every step runs as `pi -p --mode json` with `--no-extensions --no-skills --no-mcp`, inside a
sandbox (`sandbox.go`). Every step gets `read,grep,find,ls,bash`; steps that edit also get
`edit,write`. The sandbox, not a command list, limits what the agent reaches:

- **Linux: bubblewrap (`bwrap`)**, no image. Only explicit system directories (`/usr`, `/bin`,
  `/sbin`, `/lib*`, `/etc`, `/opt`) are mounted read-only; host `/`, home and `/var` are not. The
  sandbox gets an empty home, `/tmp` and `/run`. Read-only again inside: the `PATH` directories
  under home, `GOROOT` when it is under home, `~/.rustup`, `~/.dotnet`, pi's install and login
  (`~/.pi/agent`), `add_dirs` and the prompt files. The worktree is the only writable host
  directory, and only for steps that edit; anything written elsewhere vanishes with the sandbox.
  The empty home and `/tmp` are directories on disk (`<state>/agent-sm/sandbox-tmp`), deleted when
  the session ends and swept on `serve` startup, so a large download does not take RAM the way
  tmpfs would. The agent environment is an explicit allowlist of harmless variables (`PATH`,
  `HOME`, locale, terminal and Windows process essentials): API keys such as `OPENCODE_API_KEY`,
  cloud credentials, tracker tokens and SSH agents are never inherited. The Go module and build
  caches, Cargo's registry and git caches and NuGet packages: the agent writes only agent-sm's own
  cache, per job (`<state>/agent-sm/sandbox-cache/jobs/<hash>`), never the host's, so its downloads
  persist between steps, concurrent sessions never share an overlay upper directory, and it cannot
  change what the host's checks build with. With bwrap 0.11 or later the host's caches are the
  read-only layer underneath (an overlay), so nothing the host already downloaded is fetched again.
- **Windows: podman**, image `agent-sm-pi` (`SM_SANDBOX_IMAGE` to change it). Build it once with
  `podman build -t agent-sm-pi sandbox`, adding the project's toolchain with `--build-arg TOOLCHAIN=go`
  (or `"cargo rust"`, `dotnet9-sdk`). The worktree is mounted at `/work`, pi's `auth.json` read-only.
  Also read-only: `links` at their place under `/work`, and `add_dirs` under the container's home
  (`/root`) when they are under yours, so `~/x` stays `~/x`, otherwise under `/host` (`C:\x` is `/host/C/x`).
  Repos that run DeSmuME probes build `sandbox/desmume.Containerfile` instead (py-desmume plus the ROM
  dump at `/rom/pmdb.nds`; see its header).

Neither sandbox has `GH_TOKEN`, an SSH agent or the `gh` login, so only agent-sm can push, open PRs
or edit issues. The network stays open: pi needs the model provider. The role prompt goes in
`--append-system-prompt` and the task in an `@file`, so long prompts stay out of argv. The final
answer comes from the last complete assistant turn (`stopReason: "stop"`) and goes through strict
local JSON validation. Cost is the sum of pi's per-turn `usage.cost.total` in USD; a run with
unreported cost counts as unknown usage.

### Sandbox credentials

`~/.pi/agent/auth.json` is still mounted read-only into the sandbox and the network is open, so a
compromised agent session can read (though not rotate) the host's model credentials. This is a
known remaining gap. The planned credential isolation is a per-job broker or short-lived,
least-privilege provider token injected by agent-sm, replacing the direct host `auth.json` mount;
`piAuth()` serializes OAuth refreshes with a mutex until that broker lands. Until then, run
untrusted repositories only in a disposable environment or with an account/token dedicated to
that work.

The model catalog in `pi.go` lists the Claude models pi ships, OpenCode Go, the OpenCode CLI catalog
(`opencode/*`, `nvidia/*`) and the Copilot CLI catalog (`github-copilot/*`). pi only runs a model whose
provider is configured in its own `models.json`; `pi --list-models` shows which ones are.

## GitHub and linked Jira

GitHub remains the queue; Jira tickets are not independent run inputs. An issue may declare:

```markdown
## Jira
- **Jira issue:** https://your-team.atlassian.net/browse/TEAM-42
- **Jira Epic:** https://your-team.atlassian.net/browse/TEAM-1
- **Base branch:** `feature/integration` (parent Story #12).
```

Only `Jira issue` identifies this ticket's counterpart. The declared base is used for worktree
creation, the task branch, rebasing, and the draft PR's actual base. A backticked branch may
have a trailing parenthetical note without other backticked values; service edits retain it when
preserving the body. If no base is declared, `SM_BASE`/profile `base` applies. A linked Jira key
is included in the PR title.

Jira is off by default. Adapt [the Action-owned example](examples/jira-actions.json), including
your workflow's exact status names. It assumes the target repository already has a trusted
lifecycle Action, like the reference project's `sync-jira-status.yml`; agent-sm neither
installs nor replaces it. Use this independently after human review/merge:

```sh
agent-sm --config /trusted/project.json reconcile <repo-dir> <github-issue-number>
```

Standalone reconciliation uses `JIRA_USER_EMAIL` and `JIRA_API_TOKEN` from the process
environment, never profile credentials or the desktop Atlassian connection. Optional `jira.api_base`
supports a scoped-token gateway (`https://api.atlassian.com/ex/jira/<cloudId>`); `jira.site`
must still be the browser site. Both URLs must refer to the same tenant. Redirects are rejected.
Credentials are not forwarded to worker agents.

Reconciliation is **read-only status verification**: it verifies the explicit counterpart and
exact GitHub backlink, closing-issue reference, Jira PR-title token, and intended PR base.
Assignment establishes the implementation phase; only an open non-draft closing PR
establishes review, and its verified merge establishes delivery. Every PR the program opens
says "Close #N"; drafts do not advance delivery, and child completion never advances a parent. Conflicts are reported, not overwritten.
Assignee selection, Start date initialization, transitions, and failed-Action recovery stay with
the existing Action/agent integration; status alignment is not a claim that those are verified.

Results are `already aligned`, `conflict`, `blocked`, or `skipped-unavailable`; only aligned
status exits reconciliation with status 0. During intake, conflicts/invalid mappings block that
run; unavailable integrations are recorded without blocking independent code work.
Off/Action-owned modes do not add ticket creation, labels, hierarchy, sprint edits, automatic
review readiness, or additional merge permissions. Service-owned management is separate below.

## Service-owned tracker management

This opt-in mode makes the **native Go service** the tracker writer, using `gh` for GitHub
and native HTTP for Jira. LLMs only propose structured plans; they do not get tools for tracker
CRUD, retries, or monitoring. Existing `off` and `actions` profiles keep their behavior;
only `management.mode: "service"` enables the new management writes. Tracker operations and
recovery do not launch agent sessions; live tenant behavior still requires sandbox verification.

Adapt [the service profile](examples/service-management.json) in an operator-owned file outside
the target checkout. Set `management.host` and `repo` to the intended GitHub scope. Jira uses
`jira.mode: "service"`, the browser `site`, project/epic, exact issue-type/status names, and the
Start date field ID. `initial_statuses` explicitly lists earlier statuses from which the
service may advance work; unknown states block rather than guess. The service discovers a
unique direct transition to the destination status, never an implicit multi-step workflow.
`identities` explicitly maps GitHub logins to Jira account IDs;
`github_assignee` selects the configured GitHub assignee. Use only `gh auth` and environment
`JIRA_USER_EMAIL` / `JIRA_API_TOKEN` for credentials, never profile secrets or desktop connections.
The example contains placeholders, not real identities or working tenant settings. Jira-required
custom creation fields can be supplied per exact type name, for example
`"create_fields": {"Epic": {"customfield_123": "Epic name"}}`; discover actual field IDs and
values in your project, not from this example. No Jira labels are added.

Service GitHub tokens (`GH_TOKEN`, `GITHUB_TOKEN` and Enterprise variants) and Jira credentials
are removed from agent/check environments. Agent tool policies also deny tracker commands,
including RTK forms; audit/extra-permission bypasses are rejected in service mode. These are
not an OS/network sandbox: use separate least-privilege agent authentication and do not expose
service credentials in files the workers can read.

Before enabling service mode, disable overlapping Jira lifecycle Actions, issue-close and
parent-roll-up Actions, and Jira-writing skills/other agents. List workflow filenames or IDs in
`management.workflows` for preflight checks. `writers_disabled: true` is the operator's
attestation that **all** competing writers are disabled, not an instruction that disables them.
An empty workflow list does not prove there are none. Preflight can inspect only configured
workflows; other writers require operator verification. No external repository is edited automatically.

**Management permission is independent of `SM_PUBLISH`.** That variable still owns push,
PR creation and merge authorization. Enabling management separately authorizes issue updates
**even when Publish is local-only**; local-only is not a tracker-write prohibition.

### Propose, preview, approve, apply

A WorkPlan is JSON with an `id` and `items`. Each item has `id`, `title`, `body`, and
`kind` (`epic`, `story`, or `task`). Optional fields are `number` (existing GitHub issue),
`jira_key` (existing Jira counterpart), `parent`, `depends_on`, `remove_dependencies`,
`base`, `assignee`, `github_type`, `remove_parent`, `labels`, and `remove_labels`.
Labels are additive unless explicitly listed for removal; unrelated labels are preserved.
Parent and dependency references are **local item IDs
in that plan**, not issue numbers, Jira keys, or cross-plan references. For example:

```json
{
  "id": "example-plan",
  "items": [
    {"id": "story", "title": "Example feature", "body": "Define the outcome", "kind": "story"},
    {"id": "first", "title": "Implement", "body": "Implement the feature", "kind": "task", "parent": "story"},
    {"id": "second", "title": "Verify", "body": "Verify the feature", "kind": "task", "parent": "story", "depends_on": ["first"]}
  ]
}
```

The CLI interface is:

```sh
agent-sm --config /trusted/service.json issues preview <repo-dir> PLAN.json
agent-sm --config /trusted/service.json issues apply <repo-dir> DIGEST
agent-sm --config /trusted/service.json issues status <repo-dir>
agent-sm --config /trusted/service.json issues cancel <repo-dir> DIGEST
agent-sm --config /trusted/service.json reconcile <repo-dir> <github-issue-number>
agent-sm --config /trusted/service.json reconcile <repo-dir> <github-issue-number> --apply
```

Preview is read-only. Review its scope, plan, expected remote state, operations and digest.
Explicitly apply **that digest**, never an automatically selected latest plan. Structural
create/edit, hierarchy and dependency changes require approval; configured routine lifecycle
updates are automatic. Optional coding-planner `issue_plan` output and follow-up work become
pending proposal files, not automatic ticket creation. They need the same preview/approval path.
Reconcile is read-only by default on the CLI; `--apply` explicitly authorizes lifecycle repair,
not unapproved structural changes. Off/Action-owned modes remain read-only.

Plans are limited to 100 items/1 MiB and must be acyclic; remote graph validation stops
explicitly at 1,000 nodes instead of accepting incomplete evidence. `title` is an explicit
replacement. An empty `body` preserves existing descriptions; a nonempty body explicitly
replaces them after approval, with canonical links added by the service. Omitted edges are
not removals. `remove_parent: true` explicitly detaches an existing non-task; Jira Sub-tasks
must retain their Story parent. Native issue types/labels must already be available.
Worker context keeps human comments but excludes the journal-identified service progress
comment, and rejects issue/comment context above 1 MiB. GitHub collections fail explicitly
above 16 MiB rather than accepting incomplete evidence.

New and changed proposals need stable, distinct plan IDs. Completed applies are no-ops.
Started, approved batches resume after restart and on eligible web reconciliation, using the
original approval and per-operation drift checks. Re-previewing that unchanged in-flight plan
returns its original artifact. Ambiguous creates search for the exact marker/backlink before
retry; uncertainty never authorizes another POST. Resolve unknown outcomes on the trackers,
then retry the same digest. `issues cancel` stops a batch's recovery **without rollback or
deleting anything**; inspect partial resources and use explicit existing issue numbers/Jira
keys with a new plan ID before proposing replacement work. Do not edit the journal to repair it.

In the web panel, paste the WorkPlan, choose **Preview (read-only)**, inspect the displayed
JSON/digest, check its approval box, then choose **Apply approved digest**. Nothing auto-applies.
Editing the input, another preview, reconciliation, or an apply attempt clears approval.
Use **Refresh status** to inspect managed operation/item maps and sync errors, and
**Reconcile / retry** to explicitly request reconciliation/eligible retries. The web reconcile
action can write configured lifecycle repairs; it is not the read-only CLI verification command.
After an uncertain apply response, inspect status rather than blindly submitting it again.

The UI uses `GET /api/management` for `{enabled, state}`; state includes preview/item maps
and may include operations and sync errors. `POST /api/management/preview` takes the WorkPlan
directly and returns `{digest, scope, plan, expected, operations}`. Apply takes `{digest}` at
`POST /api/management/apply`; reconcile takes `{}` at `POST /api/management/reconcile`.
Both return state or an explicit non-success error. POSTs use the existing `X-SM-Token`.
Proposal and remote content is rendered as text, never trusted HTML.

### Lifecycle and limits

While `serve` runs, the service watches registered PRs and resumes managed tracking after
restart. A one-shot command runs no daemon and cannot observe later review/merge events;
keep `serve` running or reconcile manually. This does not resume a stopped coding run.
Lifecycle follows verified assignment, review-ready closing PR and merge evidence; drafts
do not imply delivery, and completing a child never rolls up its parent.
Start dates use a verified assignment event's UTC date and never overwrite an existing date.
Missing events remain pending rather than substituting today's date. Stopping/failing a run
pauses its assignment/date automation until a new implementation starts; existing PR monitoring
continues. Automatic polling stops after verified delivery; explicit reconcile still checks
completed items. A human reopening delivered work requires intervention, not an automatic re-close.

GitHub/Jira changes are **not atomic**: inspect per-operation partial results and sync errors.
Ambiguous creates block for reconciliation/operator resolution instead of blind retry.
The state-root lock coordinates processes on the same host only; there is no multi-host
coordination. Do not run competing instances from separate state roots or hosts for the same
trackers. No sprint management, broad bidirectional mirroring, automatic external-repo edits,
or extra publication/merge authorization is implied. Local syntax/fixture checks do not verify
real GitHub/Jira behavior, live credentials, tenant configuration, or integration performance.
The durable journal is under `<state-root>/management/<repository-hash>/`, separate from
rotating run logs, with private files and a per-repository process lock. Mutations append to
`oplog.jsonl` and compact automatically into `snapshot.json` (persisting `last_op_seq` across
compaction and restart), while `lease.json` enforces time-bounded fenced leases.

## Scripting the server

`serve` is also the API for scripts and agents; the page uses nothing else. Every `/api/*` read
and write route (including `GET /api/management`) requires authentication. The page bootstraps an
`HttpOnly; SameSite=Strict` browser session cookie from `GET /` and never embeds the API token in
HTML. CLI/TUI clients read the `0600` token file under the scratch root
(`<state>/agent-sm/serve-token`) and send it as `X-SM-Token`; comparisons are constant-time.

```sh
B=http://127.0.0.1:8080
TOK=$(cat "${XDG_STATE_HOME:-$HOME/.local/state}/agent-sm/serve-token")
curl -s -H "X-SM-Token: $TOK" "$B/api/state?issue=42"
curl -s -X POST -H "X-SM-Token: $TOK" -d '{"issues":[42],"publish":""}' $B/api/run
curl -s -X POST -H "X-SM-Token: $TOK" $B/api/stop
```

Other actions: `POST /api/dismiss?issue=N`, `/api/diagnose?issue=N`, `/api/diagnosis-issue?issue=N`,
and the `/api/management/*` routes above. `/api/run` takes the `runRequest` fields in `serve.go`
and rejects unknown ones. Only localhost `Host` and exact `http://` `Origin` headers are accepted,
local mode rejects non-loopback `RemoteAddr` peers, and binding a non-loopback address requires
explicit TLS (`SM_SERVE_TLS_CERT`/`SM_SERVE_TLS_KEY`). Responses carry CSP,
`X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and `Cache-Control: no-store`.
The folder browser and repository picker are confined to `SM_ALLOWED_ROOTS` (default: home plus
configured `add_dirs` and the serve repository) after `filepath.EvalSymlinks`, blocking symlink
escapes.

## Run data

- Web run data is stored under `<scratch-root>/repos/<repository-hash>/<issue>/`, with numbered retries in `attempt-1/`, `attempt-2/`, etc.
- `<scratch>/events.jsonl`: structured step results, errors (including CLI stderr), agent sessions and the exit. If a scratch directory is reused, the old event log is renamed to `events-<date>-<time>.jsonl`, not deleted.
- The scratch root is durable, so run history survives a reboot. Agents also write probe output (traces, dumps) there; delete an issue's directory when you no longer need it.
- `<scratch>/status.json`: the running session's live state. `<scratch>/run.log`: output of a run started from the page.
- Transcripts are on by default. To turn them off, untick **Save transcripts** before Run, set `"transcripts": false` in a profile, or use `SM_TRANSCRIPTS=0`. Each agent call/retry gets a separate private directory at `<scratch>/transcripts/<provider>-<step>-<unique>/`; its path is recorded in `events.jsonl`.
  - `request.json`: exact CLI arguments (including prompts), working directory, schema and start time; no environment dump.
  - `stdout.log` / `stderr.log`: raw CLI streams captured before JSON validation, including malformed output. Claude's stdout includes its message/tool stream and native usage.
  - `result.json`: agent-call outcome, finish time and any capture error. A capture failure is logged and never aborts the step; provider usage statistics still describe that provider call.
  - Captures contain only messages exposed by the CLI, not hidden model reasoning. Cancellation, output limits, startup failure or disk errors can leave partial captures; a missing native session log is recorded explicitly. Transcripts are not reconstructed for past runs.
  - Transcripts can contain source code, secrets or sensitive tool output. Directories are private (`0700`), app-created files use `0600`, and nothing expires automatically. Review/delete them when no longer needed; Copilot also retains its original local session history separately. This does **not** enable Claude's permission-bypassing **permission audit**.
- `stats.jsonl` under the run history (`SM_STATS`): one line per agent session, with its time (`t`) and repository (`repo`), shared by every working directory.
- `agent-sm stats [file]` summarizes usage and models by provider/state. The web UI follows the latest run; queue history is in memory and resets on restart, but saved run files remain available. There is no older-run picker yet.
- `runs/`: archived attempts kept in the repo as evidence for the issues that cite them. Nothing writes there.

## Platforms

Linux and Windows; macOS is not supported. Platform differences are isolated in `filelock_linux.go` /
`filelock_windows.go` (journal locking: `flock` vs `LockFileEx`) and `proc_linux.go` /
`proc_windows.go` (process groups and group kill: `setpgid`/`kill(-pid)` vs
`CREATE_NEW_PROCESS_GROUP`/`taskkill /T`/`CTRL_BREAK_EVENT`). Windows caveats:

- Check commands run via `sh -c`. Install Git for Windows: its `sh.exe` is found next to
  `git` even when only `Git\cmd` is on `PATH`.
- Group kill uses `taskkill /T`; if that misses a descendant, the one-second pipe
  timeout ends the session anyway.
- `SM_LINKS` symlinks need Windows Developer Mode (or an elevated process).
- Tests that fake providers with `#!/bin/sh` scripts self-skip on Windows; run the
  full suite on Linux or WSL.

Portability rules for the whole repository:

- No machine-specific paths in code: every location has an environment override
  (`SM_SCRATCH_ROOT`, `SM_STATS`, `SM_EXPORT`, `SM_PROBE_PYTHON`, ...) and a
  default derived from the home directory. Run history defaults to
  `$XDG_STATE_HOME/agent-sm`, else `~/.local/state/agent-sm` on every OS (on Windows,
  `%USERPROFILE%\.local\state\agent-sm`).
- Pure Go, no cgo: `CGO_ENABLED=0 go build` works for every target, so a binary can be
  cross-compiled (`GOOS=windows GOARCH=amd64 go build`) and copied to another machine.
- `.gitattributes` keeps LF line endings on every checkout, so embedded prompts, `gofmt`
  and shell scripts behave the same on Windows.
- Helper scripts (`scripts/`, `.claude/skills/*/*.sh`) need bash and standard Linux tools;
  on Windows run them from Git Bash or WSL.

## Tests

GitHub Actions runs formatting checks, `go vet`, race-enabled tests, and a build on pull
requests and pushes to `main`, using the Go version in `go.mod`. It also vets and
cross-compiles for Linux and Windows (amd64 and arm64), and runs the test suite
natively on Windows. Live agent smoke tests
remain opt-in and are not run in CI.

    go vet ./... && go test ./...
    scripts/test-affected.sh                             # only tests affected by the diff vs origin/main
    SM_SMOKE=1 go test -run Smoke -v                     # opt-in: one real pi session

Normal tests use fake CLIs and temporary repositories; they do not call paid agents or mutate Jira.
CLI flags/usage follow the installed CLI's help. Live provider and target-.NET compatibility
must be checked with these explicit smoke tests in your authorized environment.
