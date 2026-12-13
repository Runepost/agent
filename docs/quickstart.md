# Quickstart

1. **Build and init.** `make build`, then in the repo you want agents to work in: `runepost init`. This creates `.runepost/` and adds `/.runepost/run/` and `/.runepost/config.local.yaml` to the repo's shared `info/exclude`. `config.yaml`, `flows/` and `prompts/` can be committed.
2. **ClickUp.** In the list, create the statuses your flow uses (default sample: Spec, Plan, Implement, Test, Finalize, Done for the feature flow; Research, Summary, Complete for the research flow; statuses are unique across flows) and a dropdown custom field for the turn marker with an option `Needs attention`. Put the field's id in `sources.clickup.turn.id`. Export `CLICKUP_TOKEN`.
   **GitHub instead:** use `sources.github` (see the commented block in the sample config), export `GITHUB_TOKEN` (triage or write access), and write `github` in the flows' `status:` and `done:` maps. Statuses are labels `status:<name>`; the turn marker is the `needs-user` label; no setup is needed, GitHub creates labels on first use.
3. **Config.** Edit `.runepost/config.yaml`: `list-id`, `assignee`, `machine-name`. Put machine-specific values in `.runepost/config.local.yaml` (maps merge, lists are replaced).
4. **Harness permissions.** Runepost sets no skip-permissions flags. Add what you accept per harness, for example `harness.claude.args: ["--permission-mode", "acceptEdits"]`.
5. `runepost validate` until it prints `valid`.
6. **Start a task.** Assign a ClickUp task to yourself and give it the machine tag (default: your `machine-name`). Add a tag `flow:<name>` if you have more than one flow and want to choose.
7. `runepost run`. The task file `.runepost/run/tasks/CU-<id>.md` shows which steps ran; its Log section is append-only.

## Steering from ClickUp

| You do | Runepost does |
|--------|---------------|
| nothing while the marker is on | nothing: it is your turn |
| remove the marker | runs the step the status names, with your new comments in the prompt |
| move the status forward or back, then remove the marker | runs that step |
| move the status during a run | your move wins, the agent's routing is dropped |
| set the done status (no marker) | finishes: removes the machine tag, archives the task |

After the last step the branch is committed and rebased onto the base branch. Pushing and the PR are yours.
