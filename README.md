# Runepost

A Go binary that pulls ready tasks from a task source (ClickUp or GitHub Issues), runs coding-agent harnesses (`claude`, `opencode`, `copilot`) against them in git worktrees, and walks each task through a user-defined flow of steps. It also runs one small MCP server so agents and skills steer the flow the same way for every task source.

The behaviour is specified in [SPEC.md](SPEC.md). Where the spec left a choice open, [docs/implementation.md](docs/implementation.md) says what this repository does.

## Build and test

```bash
make build    # bin/runepost, static
make test     # go test -race ./...
```

Needs Go (see `go.mod`). The tests need `git` but no network access and no API keys.

## Use

```bash
cd your-repo
runepost init                 # .runepost/, sample config and flows, git exclude (run/ and config.local.yaml only)
$EDITOR .runepost/config.yaml # list-id, assignee, turn marker, worktrees
export CLICKUP_TOKEN=...
runepost validate
runepost run                  # one pass
runepost run --watch          # keep polling
```

`run --watch` is safe as a container entrypoint: when config, token, flows or anything else it needs is missing or broken, it does not exit. It logs what is wrong and retries every 10s, so fixing the files is enough (a changed environment variable still needs a new container). Without `--watch`, `run` fails right away. The log goes to stderr (`docker logs`) and to `log.file`.

On SIGTERM or Ctrl-C `run` starts no more steps, waits for the running ones to finish and exits. A second signal aborts them; they are queued again without using up a turn, and their uncommitted changes are committed to the task branch.

`runepost status` shows tasks, locks and harness usage state; `runepost unlock <task-or-worktree>` clears a stale lock. `runepost probe <harness/agent/model>` runs that agent the way a step does and checks it can call runepost's MCP server, which runepost attaches to every run by itself (claude and copilot get a per-run MCP config file, opencode gets `OPENCODE_CONFIG_CONTENT`); it posts nothing. Runepost commits to the task branch and never pushes.

See [docs/quickstart.md](docs/quickstart.md) for a first task end to end.

## Layout

```
cmd/runepost        CLI: init, validate, run, status, unlock
internal/config     config.yaml + config.local.yaml, harness definition strings
internal/flow       flow files and validation
internal/store      task file (frontmatter + append-only log), history, archive
internal/lock       run, task and worktree locks with heartbeats
internal/gitx       git helpers, exclude check, commit, rebase
internal/worktree   persistent and volatile worktree pool
internal/source     source interface; clickup/ and fake/ implementations
internal/mcp        the MCP server and its five tools
internal/harness    claude/opencode/copilot invocation, usage-limit detection
internal/prompt     prompt assembly
internal/state      harness usage-limit state
internal/engine     pickup, scheduling, step execution, outcomes, finishing
```

## Releases

Every push to `main` publishes a release with static `runepost-linux-amd64` and `runepost-linux-arm64` binaries and `checksums.txt`. The version is computed from the latest `vMAJOR.MINOR.PATCH` tag and the commit messages since it (`scripts/next-version.sh`, preview with `make next-version`):

- default: patch bump (`v0.1.0` → `v0.1.1`)
- `#minor` in any commit message: minor bump (`v0.1.4` → `v0.2.0`)
- `#major` in any commit message: major bump (`v0.2.0` → `v1.0.0`)
- `[skip release]` in the newest commit: no release

The first release is `v0.1.0`.

Every push to `main` also replaces a rolling release tagged `latest`, even when no version is published (`[skip release]`). Its assets always exist at `https://github.com/runepost/agent/releases/download/latest/runepost-linux-amd64` (and `-arm64`). It is marked pre-release, so GitHub's "Latest release" badge still points at the newest `vX.Y.Z`. Use `latest` for convenience and a version tag for reproducible image builds. Build the same assets locally with `make dist VERSION=v0.1.0 verify`.
