# smc-runner

Runs a gantt of coding tasks through Claude Code and stops only where a human is needed.

Each task goes: **plan → AI plan review → your approval → code → tests & lint → draft PR → AI code review → your approval → squash merge**.
Tasks that don't block each other run in parallel. A task's plan is written once its blockers' plans are approved, and its code once they are merged.

## Setup

```sh
make build                        # → bin/smc (Go 1.25+)
make install                      # → ~/go/bin/smc, to run it from any folder
brew install gh && gh auth login  # PRs go through gh
```

Global config, `~/.config/smc-runner/config.yaml` (all optional):

```yaml
claude:
  bin: claude
  env:
    CLAUDE_CONFIG_DIR: $HOME/.claude-personal   # which Claude account
limits:
  max_parallel: 3      # AI steps at once, across all projects
  usage_pause_at: 0.6  # pause new steps when the 5h or 7d window reaches 60%
projects:
  - /path/to/smart-assistant
```

## A project

A project is a folder whose subfolders are git repos, plus a `.smc/` folder:

```
smart-assistant/
  backend/   frontend/          # repos (origin on GitHub)
  .smc/
    project.yaml                # `smc init smart-assistant` writes a sample
    tasks/CT-1738.md            # one file per task
    prompts/                    # optional overrides of the built-in step prompts
```

A task file:

```markdown
---
id: CT-1738
title: Security
repo: backend
depends_on: [CT-1735]
---
Add rate limiting to the login endpoint…
```

`smc init` also writes `.smc/GUIDE.md`: point an AI at it ("read .smc/GUIDE.md and set this project up with me") and it walks you through the config and the gantt. Run `smc check <project>` to validate.

Edit, add or remove task files any time. A plan that isn't coded yet is redone when its task or a blocker's plan changes.

## Run

```sh
smc serve                    # every project + web page at http://127.0.0.1:7777
smc run <project>            # one project, in the terminal
smc status | show | approve | decline [-m] | retry [-m] | cancel   # terminal approvals
```

On a public repo, plans (in the PR description) and AI reviews (PR comments) are public too.

On the web page: approve or edit plans, approve PRs (ask for changes with normal PR comments, then decline), retry or cancel stuck tasks, read the logs, and see reports.

When you decline, your note wins over the step's default rules and is read literally ("5 lines" means the whole plan is 5 lines). Every later step and AI review sees it. The task page keeps every plan version and what caused it; "Start from" loads an old version back into the editor.

`project.yaml` sets the checks per repo, the commit format (`{id} - {title} - {summary}`), retry limits, the model per step, and `approvals: {plan: auto, code: auto}` to skip your gates.

Stop with Ctrl-C at any time. Running it again continues where it stopped.

`smc version` shows which commit you run. To go back to an older one: `git checkout <commit> && make install`. If a newer smc changed the format of a project's `state.db`, an older one refuses to open that project instead of damaging it.

## Safety

- Plan and review steps can only read. The coding step can edit only inside its task's worktree, and can run only the repo's check commands.
- `ANTHROPIC_API_KEY` is never passed to Claude Code, so work is billed to your subscription. A run stops if it starts using usage credits.
- Only PR comments from your own `gh` login reach the AI. Other people's are ignored, so strangers can't steer it on a public repo.
- The page listens on localhost only, and its forms need a per-run token.
