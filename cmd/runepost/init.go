package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/store"
)

const sampleConfig = `# machine-name: my-machine   # default: the host name; also the default machine tag value, compared case-insensitively
                             # set it in a container, where the host name changes with every new container

sources:
  clickup:
    prefix: CU
    token-env: CLICKUP_TOKEN   # the token comes from the environment, never from this file
    list-id: ""                # TODO: fill in
    # inbox: Backlog           # only needed if tagging is not enough to detect new tasks
    poll-interval: 60s
    step-tracking: status      # status | field
    # step-field: Step         # field mode: dropdown custom field holding the current step
    # working-status: In progress   # field mode: status while a task is in a flow
    assignee: ""               # TODO: fill in
    machine-tag: ${machine-name}
    turn:                      # marker meaning "this task needs the user"
      id: ""                   # TODO: id of the ClickUp custom field
      value: Needs attention

# GitHub Issues instead of ClickUp (configure one source only):
# sources:
#   github:
#     token-env: GITHUB_TOKEN
#     repo: owner/name
#     assignee: ""              # your GitHub login
#     machine-tag: ${machine-name}   # label that claims an issue
#     # status-prefix: "status:"     # status:<flow status> labels are the step indicator
#     # turn-label: needs-user       # label meaning "this issue needs the user"
# and in the flows use "github" instead of "clickup" in each status: and done: map.

repo:
  worktrees-dir: ../{repo}-worktrees
  base-branch: main
  parking-prefix: parking/

worktrees:
  persistent: []
  volatile: 2

# orchestrator:
#   flow: claude/flow-controller   # only when tags and flow count do not decide the flow

harness:
  claude:
    parallel: 2
    # args: ["--permission-mode", "acceptEdits"]   # no skip-permissions flags by default

mcp:
  bind: 127.0.0.1
  transport: http

lock-ttl: 15m
log:
  level: info
`

const sampleFeature = `name: feature
description: Spec, plan, implement, test and finalize a feature.
done:
  clickup: Done

steps:
  - id: spec
    name: Spec
    status: { clickup: Spec }
    agent: [claude/spec]
    timeout: 30m

  - id: plan
    name: Plan
    status: { clickup: Plan }
    agent: [claude/plan]

  - id: implement
    name: Implement
    status: { clickup: Implement }
    agent: [claude/implement]

  - id: test
    name: Test
    status: { clickup: Test }
    builtin: run
    command: make test
    timeout: 10m
    on-fail: implement

  - id: finalize
    name: Finalize
    status: { clickup: Finalize }
    builtin: rebase
    agent: [claude/rebase]   # only used when the rebase conflicts
`

const sampleResearch = `name: research
description: Research or write-up tasks with no code changes.
worktree: none
done: { clickup: Complete }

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
`

func cmdInit(wd string) error {
	st := store.New(wd)
	for _, d := range []string{st.Root, st.FlowsDir(), st.PromptsDir(), st.StateDir(), st.LocksDir(), st.TasksDir(), st.ArchiveDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	files := map[string]string{
		st.Config(): sampleConfig,
		filepath.Join(st.FlowsDir(), "feature.yaml"):  sampleFeature,
		filepath.Join(st.FlowsDir(), "research.yaml"): sampleResearch,
	}
	for p, content := range files {
		if _, err := os.Stat(p); err == nil {
			fmt.Println("kept   ", p)
			continue
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Println("created", p)
	}
	if err := gitx.FixExclude(context.Background(), wd); err != nil {
		return err
	}
	fmt.Println("git exclude ok")
	fmt.Println("next: edit .runepost/config.yaml, then run `runepost validate`")
	return nil
}
