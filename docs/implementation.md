# Implementation notes

Choices this repository made where [SPEC.md](../SPEC.md) was open or marked **ASSUMPTION**. Change this file together with the behaviour it describes.

## ClickUp

- **Machine claim:** a ClickUp *tag* named `machine-tag`. Candidates are listed by that tag and filtered client side by `assignee` (username or email).
- **Turn marker (`turn.id`, open point 11):** a *dropdown custom field* of the list, found by id. The marker is present when the field holds the option named `turn.value`; set and cleared through the custom field API. `validate` fails if the field or option does not exist.
- **Field mode (open point 16):** the step is the dropdown option named like the step `name`. Reading and writing it uses the same custom field calls as the marker. Unverified against a live workspace.
- **Own comments:** comments posted by runepost end in a `— runepost` line; they are never fed back into prompts.
- Rate limits: a 429 blocks further calls until `X-RateLimit-Reset`.

## MCP

- Streamable-HTTP style JSON-RPC over `POST` only, one server per `run`, bound to `mcp.bind` on a random port. `mcp.transport: stdio` is accepted by config but **not implemented**; `validate` and `run` reject it.
- Per-run config, written to `run/tasks/<task>/mcp/` with mode 0600 and removed after the run (**ASSUMPTION**, verify per harness version): claude `--mcp-config <file>`, copilot `--additional-mcp-config @<file>`, opencode via the `OPENCODE_CONFIG_CONTENT` environment variable.
- `reject` requires non-empty feedback; `goto_step` feedback is optional.

## Flow and engine details

- **Turn counter:** the highest `{step}.{n}.p.md` in `history/` plus one. A run that never started (all harnesses in a usage-limit window, shutdown) deletes its files, so no turn is consumed.
- **Accepted artifacts:** the frontmatter keeps `artifacts: {step: turn}` for the latest artifact of a step that was not rejected. Prompts read that file fresh from `history/`, so edits are included. `run/tasks/<task>/<step>.md` is a copy.
- **Feedback pointer:** `feedback:` in the frontmatter names the `.f.md` file that sent the task to its current step; it is cleared after that step has run.
- **`max-turns`:** counts runs of a step since the last escalation. After the marker is removed the count starts again (`turn-floor:` in the frontmatter), otherwise a task would park forever.
- **Retries** rerun the same turn (files are overwritten) with exponential backoff from 10 s. A failing `builtin: run` (non-zero exit) is not an error: it goes to `on-fail`.
- **Defaults:** step timeout 45 min, usage-limit fallback sleep 1 h when the harness gives no reset time, attachment limit 25 MB.
- **Parallelism:** a harness is counted against `harness.<name>.parallel` while a run holds it. A task whose chain is entirely blocked or at its cap stays queued and `run` exits when nothing else can start.
- **Dirty worktree after a step:** the worktree is kept, the task gets state `failed` and the marker with the reason.
- **Branch:** `branch-created` in the frontmatter records that runepost made the branch, so the "branch already exists" check applies only to the first worktree step.
- **Flow-controller:** the answer is the last JSON object containing a `flow` key in the harness output.
- **Cancelling a task (open point 7)** is not implemented.
- **ClickUp and GitHub Issues** are the sources; configure exactly one (`sources.clickup` or `sources.github`). Flows name statuses per source (`status: { github: Spec }`, `done: { github: Done }`). `source.Source` is the seam for more.
- **GitHub conventions** are all labels: `machine-tag` claims an issue, `status:<name>` (prefix configurable) is the step indicator, `turn-label` (default `needs-user`) is the turn marker. Closing the issue is the done state, with the done status label set first. Only status mode exists (no field mode, no working status). Labels are created by GitHub the first time they are added. There are no attachments, so nothing is downloaded. Pull requests are skipped. The token needs triage or write access to the repo (`validate` checks). Polling uses ETags and honours `Retry-After` and `X-RateLimit-Reset`.
- **`validate`** also warns about harness binaries that are not on `PATH`.

## From the previous version

The earlier `superagent` design (SQLite run history, daemon with control socket and sleep file, GitHub/Trello/ClickUp adapters, workflow gates by status name, `-dry-run`) was replaced wholesale. State now lives in `.runepost/` files only; there is no database.
