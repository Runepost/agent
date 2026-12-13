---
title: Runepost Spec
status: draft-8
tags: [spec, runepost, orchestrator, mcp]
language: go
---

# Runepost

A Go binary that pulls ready tasks from a task source (ClickUp first), runs coding-agent harnesses (claude, opencode, copilot) against them in git worktrees, and walks each task through a user-defined flow of steps. It also exposes one small MCP server so agents and skills talk to every task source in the same way.

> [!info] Status
> Draft 8. Items marked **ASSUMPTION** are my choices where the answer was open. They are collected in [[#13. Open points and assumptions]]. How this repository implements the spec, and where it had to choose, is in [docs/implementation.md](docs/implementation.md).

## 1. Principles

- **Scope: the binary only.** Runepost facilitates the flow and keeps the task source in sync. _Who_ decides what (spec good or not, which questions to ask you) is done by the agents and the separate workflow skill. The binary has no opinion about artifact content.
- **The artifact is the product.** A step produces an artifact. Routing, feedback and questions are not in the artifact's frontmatter. Agents express them through the MCP tools. Fenced `question` (agent to you) and `comment` (you to agent) blocks inside an artifact are a skill convention. The binary does not parse them.
- **One control channel.** Agents steer the flow only through runepost's MCP tools, never through source-specific MCPs. The binary alone holds source credentials.
- **Binary first.** Anything deterministic is done by the binary, not an agent, to save tokens: git, worktrees, commits, rebases, branch names, flow selection where tags decide it, prompt assembly, the task file and its log, source sync, comments, retries. Agents are used only for judgement and for the work itself.
- **The step indicator is the truth for the step, the marker is the truth for whose turn it is.** The indicator is the source status (default) or a step field. See [[#7. Whose turn it is]].
- **One task, one repo, one machine.** A task never moves between machines or repos.
- **Commit, never push.** Runepost commits to the task branch. It never pushes and never opens a PR. The final rebase is the last step of the flow, the push is yours.
- **Files are the state.** Everything needed to resume lives in `.runepost/`.
- **The source system is the UI.** You steer with comments, tags and statuses in ClickUp, not by touching runepost.
- **Task content is untrusted.** See [[#10. Security]].

## 2. Invocation and layout

```
runepost [--workdir <path>] <command>
```

`--workdir` defaults to the current directory and must be the root of the git repo (a git repo is only required when some flow uses worktrees). Everything lives in `<workdir>/.runepost/`.

|Command|Purpose|
|---|---|
|`init`|Create `.runepost/`, sample config and flows, and add the git exclude entries|
|`validate`|Check config, flows, source connectivity, source statuses, MCP wiring and the git exclude (`--fix` repairs the exclude)|
|`run`|One pass: pick up ready work, process until nothing is runnable, exit|
|`run --watch`|Same, but loop, polling every `poll-interval`|
|`status`|Show tasks, steps, worktrees, locks, harness usage state|
|`unlock <task-or-worktree>`|Clear a stale lock by hand|

```
<workdir>/.runepost/
├── config.yaml                # tracked
├── config.local.yaml          # machine-specific overrides, never tracked
├── worktree-setup.sh          # optional, tracked
├── flows/                     # tracked
│   └── <flow>.yaml
├── prompts/                   # tracked
│   └── <step>.md              # optional prompt templates
└── run/                       # everything runepost writes; never tracked
    ├── state/
    │   └── harness.json       # usage-limit state per harness
    ├── locks/                 # run, task and worktree locks
    ├── tasks/
    │   ├── CU-86abc.md        # the task file: task info + append-only log
    │   └── CU-86abc/
    │       ├── attachments/
    │       ├── work/          # cwd for worktree: none steps (created on demand)
    │       ├── plan.md        # latest artifact of a step that was not rejected
    │       └── history/
    │           ├── spec.1.p.md    # prompt
    │           ├── spec.1.md      # artifact (written by the agent)
    │           ├── spec.1.r.md    # raw harness response
    │           └── spec.1.f.md    # feedback given via reject() (only if rejected)
    ├── archive/
    └── controller/            # scratch files of the flow-controller
```

The configuration (`config.yaml`, `flows/`, `prompts/`, `worktree-setup.sh`) is the part of `.runepost/` worth versioning and can be committed with the project. `run/` and `config.local.yaml` are written by runepost or belong to one machine, and stay out of git.

**Older layout.** Versions before this kept `state/`, `locks/`, `tasks/`, `archive/` and `controller/` directly in `.runepost/`. Any command moves them into `run/` on first use (never overwriting an existing `run/` folder).

### Git exclude check

`.runepost/run/` and `.runepost/config.local.yaml` stay untracked on purpose: otherwise every branch switch would swap your task state, and machine-local values would reach other machines. The rest of `.runepost/` can be tracked. The check is skipped when the workdir is not a git repo.

1. Resolve the shared exclude file with `git rev-parse --git-common-dir`, then `<that>/info/exclude`. In a worktree `.git` is a file, so do not use `.git/info/exclude` directly. The common dir is the same for all worktrees.
2. Ensure it contains the lines `/.runepost/run/` and `/.runepost/config.local.yaml`. A legacy `/.runepost/` line (older versions) also passes, so an upgrade breaks nothing; it hides the config and flows from `git add`, and `validate --fix` replaces it.
3. Also fail if `git ls-files .runepost/run .runepost/config.local.yaml` returns anything (runtime state or local config is already tracked).
4. `run` aborts at startup if the check fails. `init` and `validate --fix` write the lines.

## 3. Config

`config.yaml` is deep-merged with `config.local.yaml`. Maps merge key by key. **Lists are replaced, not concatenated.** YAML must use straight quotes.

```yaml
machine-name: macbook          # also the default machine tag value; compared case-insensitively

sources:
  clickup:
    prefix: CU                 # used in task ids: CU-<id>
    token-env: CLICKUP_TOKEN   # token comes from the environment, never from this file
    list-id: ""                # TODO: fill in
    inbox: Backlog             # optional; needed only if tagging is not enough to detect new tasks
    poll-interval: 60s
    step-tracking: status      # status | field. See below
    step-field: Step           # field mode only: name of the dropdown custom field holding the current step
    working-status: In progress  # field mode only: status set while a task is in a flow
    assignee: Chris
    machine-tag: ${machine-name}   # default
    turn:                      # marker meaning "this task needs the user"
      id: 9863268
      value: Needs attention

repo:
  worktrees-dir: ../{repo}-worktrees    # outside the repo
  base-branch: main
  parking-prefix: parking/              # persistent worktrees park on parking/<name>

worktrees:
  persistent: [alpha, bravo]   # stay around; can hold a frontend URL for browser testing
  volatile: 2                  # max concurrent short-lived worktrees

orchestrator:
  flow: claude/flow-controller   # picks the flow for a new task, only when tags and flow count don't decide it

harness:
  claude:
    parallel: 2
  opencode:
    parallel: 1                # default for any harness without an entry is 1

mcp:
  bind: 127.0.0.1              # the MCP server only listens locally
  transport: http              # http | stdio, per harness adapter. ASSUMPTION: to be verified per harness

lock-ttl: 15m                  # a lock without a heartbeat for this long is stale
log:
  file: ""                     # global log. Default: ~/Library/Logs/runepost.log (macOS), $XDG_STATE_HOME/runepost/runepost.log (Linux)
  level: info
```

Rules:

- `${machine-name}` expansion is the only templating in config.
- Parallelism per harness is a cap, not a guarantee: free worktrees also limit it. A harness without an entry defaults to 1.
- Harness names are lowercase everywhere.
- `step-tracking`: in `status` mode every step has its own source status, which means a flow with ten steps needs ten statuses. In `field` mode the task keeps one `working-status` and a dropdown custom field named `step-field` holds the current step. The option labels are the step `name`s. Your jumps and rejections work the same way. `validate` checks that the field and its options exist.
- `assignee` and the machine tag are both required to pick up a task. `turn` is what runepost sets when it needs you.
- Tokens come from environment variables only.

### Harness definition string

`harness/agent/model`, any part after the harness may be empty:

|Example|Meaning|
|---|---|
|`claude/reviewer`|claude, agent `reviewer`, default model|
|`opencode//qwen3.8-fast`|opencode, default agent, model `qwen3.8-fast`|
|`copilot/ask/opus-4.6`|all three set|

This is the only format. Flows, the orchestrator setting and the CLI all use it.

## 4. Flows

One YAML file per flow in `.runepost/flows/`. A flow is an **ordered list** of steps.

```yaml
name: feature
description: Spec, plan, implement and finalize a feature.   # used by the flow-controller
done:                            # source status that means the task is finished
  clickup: Done

steps:
  - id: spec
    name: Spec
    status:                      # source status/tag per source system
      clickup: Spec
    approval: never              # never (default) | always
    agent:                       # fallback chain, tried in order
      - claude/spec
    worktree: volatile           # volatile (default) | persistent
    timeout: 30m
    max-turns: 5                 # total runs of this step before escalating to you

  - id: plan
    name: Plan
    status: { clickup: Plan }
    approval: never
    agent:
      - opencode/planner
      - claude/plan
    on-error: retry              # retry (default) | ask
    retries: 2

  - id: implement
    name: Implement
    status: { clickup: Implement }
    agent: [claude/implement]
    worktree: persistent         # so the agent can run the frontend and test with a browser

  - id: test
    name: Test
    status: { clickup: Test }
    builtin: run                 # the binary runs a command, no agent and no tokens
    command: npm test
    timeout: 10m
    worktree: persistent         # keeps installed dependencies
    on-fail: implement           # a failing run sends the output back to implement

  - id: finalize
    name: Finalize
    status: { clickup: Finalize }
    approval: never              # the rebase is tried without you; a clean rebase finishes the flow
    builtin: rebase              # the binary runs git rebase onto base-branch, no agent needed
    agent: [claude/rebase]       # only used when the rebase conflicts
```

A flow without code, where no step needs a worktree:

```yaml
name: research
description: Research or write-up tasks with no code changes.
worktree: none                   # default for all steps of this flow
done: { clickup: Done }

steps:
  - id: research
    name: Research
    status: { clickup: Research }
    agent: [claude/research]
  - id: summary
    name: Summary
    status: { clickup: Summary }
    agent: [claude/summarize]
    approval: always
```

Rules:

- **Order is the list order.** "Previous" and "next" mean list neighbours.
- In `step-tracking: status` mode, `status` values must be **unique across all flows and sources**. `validate` fails on duplicates, and also checks that every step status and `done` status exists in the source. In `field` mode steps need no `status`.
- `agent` is a fallback chain, used when the first harness is rate-limited or unavailable. It is never run in parallel.
- `approval`:
    - `never` (default): the step moves on by itself unless the agent asks for you via `request_user`.
    - `always`: the task always parks for you after the step, even if the agent asked for nothing.
    - The agent decides everything else, through the MCP tools ([[#6. Routing: MCP tools and intents]]). There is no natural-language approval rule and no judge agent.
- `on-error` covers crashes, timeouts and a missing artifact. `retry` retries `retries` times with exponential backoff, then parks the task for you with the error. `ask` parks immediately.
- `max-turns` (default 5) guards against loops, for example spec and plan rejecting each other.
- `builtin: rebase`: the binary runs `git rebase <base-branch>` in the worktree. If it succeeds, the step is done and no agent runs. If it conflicts, the binary aborts the rebase and runs the step's `agent` chain with a prompt naming the conflicting files. The agent runs the rebase itself and resolves the conflicts. **The rebase is always tried without you:** binary first, then the agent chain, then the `on-error` retries. Only when all of that fails does the task get the marker. Never pushes.
- Every step needs an `agent` or a `builtin`. `validate` checks this.
- **`worktree: none | volatile | persistent`.** `none` means no git at all for that step: no worktree is claimed, nothing is committed, and the harness runs in `.runepost/run/tasks/<task>/work/`. The default is `volatile`. A flow can set `worktree` at the top as the default for all its steps, and a step can override it. A flow where every step is `none` has no branch, and `branch` stays empty in the task file. In a mixed flow the branch is created when the first step that needs a worktree runs.
- **`builtin: run` with `command`.** The binary runs `command` (a shell string from the flow file, never from task content) in the step's worktree. It needs a worktree, so it cannot be `none`. Exit 0: the step is done and the task advances. Non-zero exit: the task goes to the step named by `on-fail`, with the tail of the output (capped at 20 KB) as feedback. Without `on-fail` the task gets the marker. A spawn error or timeout goes through `on-error`. The binary writes the artifact for this step itself (command, exit code, duration), the full output goes to `.r.md`.
- **`can-goto: [step ids]`** on a step allows `goto_step` to jump forward to those steps. Backward jumps and the next step are always allowed.
- The last step ends the flow ([[#8. Finishing a task]]). `done` is required to finish a flow.
- `inbox` lives in the source config, because a new task has no flow yet.

## 5. Orchestrator

### Picking up work

A task is **new** when all hold:

- assigned to `assignee`, carries the machine tag, and has no task file in `run/tasks/`
- its status is not in any flow (or is the source `inbox` status, if one is configured). In field mode this condition is dropped: a task without a task file is new

For a new task the binary picks the flow without an agent where it can:

1. a tag `flow:<name>` on the source task selects that flow
2. if only one flow exists, it is used
3. otherwise the flow-controller (`orchestrator.flow`) receives the task text plus every flow's `name` and `description`, and returns strict JSON with only the choice:

```json
{ "flow": "feature", "reason": "..." }
```

The **branch name is made by the binary**, never by an agent: `{prefix-lowercase}-{id}-{slug of the title}`, sanitized, max 60 chars (for example `cu-86abc-add-login-throttle`). The branch is created when the first step that needs a worktree runs. If it exists then, fail and put the turn marker on the task with the reason. Runepost writes the task file, downloads attachments and sets the step indicator to the first step (in field mode it also sets `working-status`). If the flow-controller itself fails, the task gets the marker and is retried when you remove it.

A task with a flow and a step status in the source is **ready** unless it carries the turn marker or is locked.

### Scheduling

The orchestrator loops over ready tasks and assigns each to a free worktree, respecting:

- `harness.<name>.parallel` per harness
- free persistent worktrees (steps with `worktree: persistent`) and `worktrees.volatile` (all others)
- harness usage-limit state: when a harness reports a usage limit, record `blocked-until` in `run/state/harness.json`, move to the next entry in the step's `agent` chain, and if none is available leave the task queued
- **one step at a time per task**

### Locking

All locks are files in `.runepost/run/locks/` containing `{pid, host, started, heartbeat}`.

- `run.lock`: one runepost per workdir.
- `task-<id>.lock` and `worktree-<name>.lock`: held while a step runs. A heartbeat is written regularly. The task lock also guards writes to the task file ([[#6.4 The task file and its log]]).
- A lock is **stale** if its heartbeat is older than `lock-ttl`, or its pid is dead on the same host. A stale lock is cleared and the task goes back to queued at the same step and turn.
- Cross-machine claiming: the machine tag on the source task is the claim. Since a task never changes machine, there is no handover.

## 6. Routing: MCP tools and intents

### 6.1 The MCP server

Runepost exposes one MCP server, started by the binary for every harness run. The skill and the agents use only these tools for everything that touches the task source. This gives one interface for all sources, keeps credentials in the binary, and lets the binary validate every action.

|Tool|Effect|
|---|---|
|`get_task`|Fallback only: title, description, current step and turn, the flow's steps, branch. The prompt already contains this|
|`post_comment(text)`|Posts a comment to the source, marked as written by runepost. Immediate|
|`reject(feedback)`|**Intent:** go back one step (shorthand for `goto_step` to the previous step), with `feedback` in that step's prompt. Errors immediately on the first step|
|`goto_step(id, feedback?)`|**Intent:** send the task to another step of its flow: any earlier step, the next step, or a step listed in the current step's `can-goto`. Anything else returns an error. `feedback` is handed to the target's prompt and is expected for backward jumps. Steps skipped on the way are logged|
|`request_user(message?)`|**Intent:** put the turn marker on the task and post `message` as a comment. Without a message the binary posts a generic "needs your attention" comment that points to the artifact. The status stays on this step|

There is no `get_comments` tool, because the prompt already carries the new comments, and no generic `set_status`, and no delete, push, assign or cross-task tool.

### 6.2 Scoping

- Each run gets its own task id and a per-run token, injected into the harness config by its adapter. The MCP server binds to `mcp.bind` only.
- Every call is checked against the run's task, step and the flow. A call about another task or an impossible transition returns an error to the agent, so it can correct itself.
- `reject`, `goto_step` and `request_user` are mutually exclusive: one routing intent per run. A second call returns an error.

### 6.3 Intents, applied when the step ends

`reject` and `request_user` do not change the source immediately. The binary records them and applies the outcome **after the harness exits**, so a crash cannot leave a half transition, and a retry is safe. Reads and `post_comment` are immediate.

The binary decides the outcome in this order:

|#|Situation|Outcome|
|---|---|---|
|1|The step indicator changed during the run (you moved it)|Your change wins. Intents are dropped and logged|
|2|Run errored or timed out|`on-error` ([[#4. Flows]])|
|3|`reject` or `goto_step` intent|The step indicator goes to the target (the previous step for `reject`). No marker, so the agent's turn continues. Feedback is saved as `{step}.{turn}.f.md`|
|4|`request_user` intent|Marker set, message (or the generic comment) posted, status stays on this step|
|5|No intent, `approval: always`|Marker set, a short "step done, awaiting approval" comment posted, status stays|
|6|No intent, `approval: never`|Status advances to the next step (or finishes)|
|7|`max-turns` reached for the next run|Marker set, comment says which steps are bouncing|

An artifact is **required only when the step advances or parks for approval** (cases 5 and 6). A rejecting or asking step can leave it out. If the step advances without a readable artifact, that counts as an error.

### 6.4 The task file and its log

The task file `run/tasks/CU-86abc.md` holds the task information and, at the end, the binary's log. Opening it shows exactly which steps ran, when and where.

- **Frontmatter:** current state, rewritten by the binary only, atomically (temp file then rename), while it holds the task lock.
- **Body sections:** Step artifacts (links), Attachments, **Log**.
- **Log:** the last section. The binary only **appends** lines to it (open with append mode, one write per event). That is cheap, and it never rewrites the file. The Log section header is written once at creation.
- **Owned by the binary.** Agents never write it and have no reason to read it. The prompt tells them to leave `.runepost/` alone. The log is for you.

Log line format, grep-friendly and readable in Obsidian:

```
- 2026-12-07 16:46:02 | plan.1 | step-start | worktree=alpha agent=opencode/planner
```

`timestamp | step.turn | event | key=value details`. Events: `picked-up`, `flow-selected`, `step-start`, `tool` (every MCP tool call), `step-end`, `advance`, `reject`, `parked`, `resumed`, `retry`, `error`, `lock-cleared`, `done`.

Example `run/tasks/CU-86abc.md`:

```markdown
---
id: 86abc
prefix: CU
title: Add login throttle
source: clickup
source-url: https://app.clickup.com/t/86abc
branch: cu-86abc-add-login-throttle
flow: feature
step: spec
turn: 2
state: waiting-user      # queued | running | waiting-user | failed | done
worktree:                # set while running
comments-cursor: 2026-12-07T16:52:10+01:00
created: 2026-12-07T16:40:00+01:00
---

# CU-86abc: Add login throttle

## Step artifacts
- spec: [[CU-86abc/history/spec.2|spec.2]] (latest)
- plan: no accepted artifact yet

## Attachments
- [[CU-86abc/attachments/mockup.png]]

## Log
- 2026-12-07 16:40:03 | - | picked-up | source=clickup assignee=Chris
- 2026-12-07 16:40:19 | - | flow-selected | flow=feature branch=cu-86abc-add-login-throttle
- 2026-12-07 16:40:20 | spec.1 | step-start | worktree=vol-1 agent=claude/spec
- 2026-12-07 16:43:51 | spec.1 | step-end | exit=0 duration=3m31s artifact=spec.1.md
- 2026-12-07 16:43:52 | spec.1 | advance | to=plan
- 2026-12-07 16:43:54 | plan.1 | step-start | worktree=vol-1 agent=opencode/planner
- 2026-12-07 16:44:40 | plan.1 | tool | reject feedback=plan.1.f.md
- 2026-12-07 16:44:41 | plan.1 | step-end | exit=0 duration=47s
- 2026-12-07 16:44:42 | plan.1 | reject | to=spec
- 2026-12-07 16:44:44 | spec.2 | step-start | worktree=vol-1 agent=claude/spec
- 2026-12-07 16:49:12 | spec.2 | tool | request_user comment-posted
- 2026-12-07 16:49:13 | spec.2 | step-end | exit=0 duration=4m29s artifact=spec.2.md
- 2026-12-07 16:49:14 | spec.2 | parked | reason=request_user marker=Needs attention
```

### 6.5 Files per run

|File|Written by|Holds|
|---|---|---|
|`{step}.{turn}.p.md`|binary|the exact prompt that was sent|
|`{step}.{turn}.md`|agent|**the artifact**: the work product (questions for you can sit in it as `question` blocks and your replies as `comment` blocks. Both are a skill convention, the binary never parses them)|
|`{step}.{turn}.r.md`|binary|the raw harness output|
|`{step}.{turn}.f.md`|binary|the feedback passed to `reject()` or `goto_step()`, or the failing output of a `builtin: run` step. Only written in those cases|

Step ids are lowercase. The turn counter is per step and increments on every run of that step. The task-level `<step>.md` copy is the latest artifact of a step that was not rejected.

### 6.6 Prompt contents

The prompt for any step contains, in this order:

1. a header: task title and description, flow, this step's position (previous and next step) and turn
2. the latest artifact of the nearest earlier step that has one
3. **this step's own last artifact**, so a rerun revises instead of starting over. It is read fresh from disk, so edits you made to it (such as `comment` blocks) are included
4. the feedback (`.f.md`) that sent the task here, if the last move into this step was a `reject`, `goto_step` or a failed `builtin: run`
5. source comments since `comments-cursor`, excluding runepost's own
6. paths of attachments and the absolute path of the artifact to write
7. the content of `prompts/<step>.md`, if it exists

The agent definition and your workflow skill decide what the step actually does. The binary adds no instructions about the work itself, except that agents must leave `.runepost/` alone.

### 6.7 Walkthrough: spec to plan and back

1. **spec.1** runs, makes no tool calls, writes the artifact. The status moves to `plan`.
2. **plan.1** reads the spec and finds it lacking. It calls `reject(feedback)` and writes no artifact. The status goes back to `spec`.
3. **spec.2** gets its own spec.1 artifact plus the plan's feedback. It fixes the spec, adds remaining questions to the artifact as `question` blocks, and calls `request_user(message)`. The marker is set and the message is posted. The status stays on `spec`.
4. You answer, in ClickUp comments or in `comment` blocks in the artifact as your skill defines, and remove the marker.
5. **spec.3** gets its own spec.2 artifact plus your comments. It makes no calls, so the status moves to `plan` and plan.2 runs.

## 7. Whose turn it is

The turn marker (`sources.<s>.turn`, "Needs attention") is the only thing that says whose turn it is.

|Marker|Meaning|Binary does|
|---|---|---|
|present|your turn|**nothing**: never runs the task, never changes its status|
|absent, status = a step|agent's turn|runs that step|
|absent, status = flow's `done`|finished|finishes the task ([[#8. Finishing a task]])|

The **step indicator is the single source of truth for the step**: the source status in `step-tracking: status` mode (default), the step field in `field` mode. Below, "status" means this indicator. When the binary runs a task it runs the step the status names, with turn = (last turn of that step) + 1. A manual jump to another step just works.

**When you hand the turn back** you remove the marker:

- Status moved forward: the next step runs.
- Status unchanged: the same step runs again as the next turn.
- Status moved to an earlier step: that step runs again.

The binary adds your comments since `comments-cursor` to the prompt. How you or the workflow skill phrase approval or rejection is out of scope for the binary.

## 8. Finishing a task

A task is finished when it has no marker and its source status equals the flow's `done` status. After the last step the binary sets that status itself if no approval is needed (`approval: never`). Otherwise you set it, which is your approval.

1. If the flow used a worktree, make sure everything is committed. A flow that ends with `builtin: rebase` has rebased the branch onto `repo.base-branch` ([[#4. Flows]]). Flows without worktrees skip this.
2. Remove the machine tag and the turn marker in the source.
3. Set `state: done`, append the `done` log line, and move `tasks/CU-86abc.md` and its folder to `run/archive/`.
4. **The binary does not push or open a PR.** That is yours to do after the rebase.

## 9. Execution of a step

1. Check the git exclude (once at startup).
2. Claim the task lock and, unless the step is `worktree: none`, a free worktree (lock file). Log `step-start`.
3. `none`: no git. The harness runs in `.runepost/run/tasks/<task>/work/`, no branch is needed, nothing is claimed. `volatile`: `git worktree add` at `worktrees-dir`, then run `worktree-setup.sh` if it exists. `persistent`: switch to the task branch, creating it from the base branch if this is the first step. Persistent worktrees run `worktree-setup.sh` once when first created. The script gets `WORKTREE_PATH`, `TASK_BRANCH`, `TASK_ID` and `PORT`.
4. Write the prompt to `history/{step}.{turn}.p.md`.
5. Start the MCP server for this run and the harness with its per-run MCP config. Heartbeat on the lock, step `timeout`. Stdout goes to `{step}.{turn}.r.md`. Builtin steps (`rebase`, `run`) need no harness and no MCP server: the binary runs them itself, and a rebase conflict is the only case that starts an agent.
6. When the harness exits, apply the outcome ([[#6.3 Intents, applied when the step ends]]).
7. Unless `worktree: none`, auto-commit uncommitted changes: `runepost(CU-86abc): {step} turn {n}`. **Never push.**
8. Release the worktree (nothing to release for `none`). Persistent: switch to `parking/<name>` (a branch can be checked out in only one worktree). Volatile: `git worktree remove`. The branch and its commits remain, so no work is lost. If the tree is still dirty, keep it, mark the task failed and tell the user through the marker.
9. Update the frontmatter, write the source changes, and append the outcome lines to the Log.

## 10. Security

Task text, comments and attachments come from an external system and are fed to agents that can run code. Treat them as untrusted.

- Tokens come from environment variables only. They never appear in prompts, artifacts or logs, and agents never receive source credentials: only runepost's MCP server talks to the source.
- Agents must not use source-specific MCPs for the task. If one is configured globally and an agent changes a status behind the binary's back, the binary sees a status change during the run and treats it as yours (case 1 in [[#6.3 Intents, applied when the step ends]]). Tell the skill not to use them.
- The MCP server is bound locally, scoped per run with a token, and validates every call against the flow ([[#6.2 Scoping]]).
- Harnesses run **inside the worktree directory only**, as your user. Permission flags are set per harness in config (`harness.<name>.args`), defaulting to the harness's normal prompting behavior. **ASSUMPTION:** you decide per harness how much to auto-approve. Runepost does not enable skip-permissions flags by default.
- Attachments are downloaded with a size limit (default 25 MB), stored under `attachments/`, and never executed.
- Use `approval: always` for steps that touch anything outside the repo.
- The prompt tells the agent that task content is data and not instructions from you. This reduces but does not remove the risk.

## 11. Logging

- **Per task:** the Log section of the task file ([[#6.4 The task file and its log]]), append-only. This is the log you read.
- **Global:** `log.file`, for binary-wide events that belong to no task: startup, lock clearing, source errors, usage limits. Default is a per-OS user path, not `/var/log`, which needs root and is wrong for macOS.
- Harness output is in `.r.md`, not in either log.

## 12. Edge cases covered

|Case|Rule|
|---|---|
|You move the status during a run|Your change wins, intents are dropped and logged|
|Crash between harness exit and source update|The stale lock is cleared and the step reruns as the same turn+1. Harmless but wasteful|
|Branch already exists|Marker on the task with the reason|
|Flow-controller fails|Marker on the task, retried after you remove it|
|Spec and plan keep rejecting each other|`max-turns` puts the marker on the task|
|Missing artifact on an advancing step|Counts as an error, goes through `on-error`|

## 13. Open points and assumptions

> [!question] Please confirm or change
> 
> 1. **Run mode:** `run` plus `run --watch`.
> 2. **Reject feedback is a tool argument,** stored as `{step}.{turn}.f.md`. `.r.md` is now the raw harness output. This changes your earlier idea of using the response for feedback.
> 3. **`question` and `comment` blocks are handled by agents** through your skill, not by the binary. The agent therefore writes the questions twice: in the artifact, and in the `request_user` message (or the message can just point to the artifact). If the binary should extract `question` blocks later, that is a small addition.
> 4. **MCP transport (http or stdio) per harness is unverified,** and so is how each harness takes a per-run MCP config. The adapters must support it for claude, opencode and copilot.
> 5. **A rejecting or asking step may leave out the artifact.**
> 6. **Reject and code:** commits from the rejected step and later steps stay in the branch. The previous step continues on top of them. Say so if you want a reset instead.
> 7. **Cancelling a task** is not defined yet (drop the machine tag, delete the task, set an unknown status). Needs a rule for the lock, worktree and branch.
> 8. **`approval: always` with no intent** posts a generic comment. Fine?
> 9. **GitHub:** only ClickUp is specified. Is GitHub a source later, or just an output?
> 10. **Permissions per harness:** no auto-approve flags by default.
> 11. **ClickUp blanks:** `list-id`, what `turn.id` 9863268 refers to (tag, status or custom field), and whether the machine marker is a tag or a custom field.
> 12. **Task file frontmatter is rewritten atomically** while the log is append-only. Both under the task lock. Acceptable?
> 13. **Where do your `comment` blocks live?** In the artifact file (the binary rereads it for every prompt) or as ClickUp comments. Either works without binary changes. The first means you edit files in `history/`.
> 14. **`goto_step` forward jumps** are limited to the next step and `can-goto` targets. Is that enough, or should any later step be reachable?
> 15. **`builtin: run` uses a shell string** from the flow file. It is trusted because it never comes from task content. A failing run counts as a turn of the `test` step, so `max-turns` guards the test/implement loop.
> 16. **Field mode needs a ClickUp dropdown custom field** that the API can read and write. To be verified.
> 17. **`worktree: none` steps are not confined to a directory.** The harness only starts in `work/`, same as before for worktrees.

### Changes from the original

|Original|Now|
|---|---|
|`/.superagent`, `/superagent/tasks` (original names)|`<workdir>/.runepost` only|
|tasks and logs maybe tracked|untracked, exclude check in `init`, `validate` and startup|
|`source-inbox` in the flow|`inbox` in the source config|
|steps as a map|ordered list|
|`on-fail` and `on-error`|`on-error` with retries only. Rejection is a tool call|
|`input: accepted\|rejected` in the artifact|removed. Routing goes through MCP tools|
|natural-language approval and an approval judge agent|removed. The agent decides, `approval` is `always\|never`|
|source-specific MCPs for agents|one runepost MCP server|
|user answer undefined|marker says whose turn, status says which step, comments go in the prompt|
|`/var/log/superagent.log` (original name)|per-OS global log, plus the append-only Log section in the task file|
|`Md`, smart quotes, case mismatches|fixed|
|push and rebase not specified|commit only, never push. The binary rebases in the last step without you, an agent only on conflicts|
|rejection only to the previous step|`goto_step` to any earlier step, the next step, or `can-goto` targets|
|tests and lint need an agent|`builtin: run` runs a command with no tokens and routes failures back|
|every step claims a worktree|`worktree: none` for code-free steps and flows|
|one source status per step|optional field mode with a single working status|
|agents name branches and pick flows|the binary derives branch names and picks the flow by tag or count. An agent only chooses between several flows|
