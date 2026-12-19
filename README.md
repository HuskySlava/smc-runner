# smc-runner

Runs a gantt of coding tasks through Claude Code and stops only where a human is needed.

Each task goes: **plan → AI plan review → your approval → code → tests & lint → draft PR → AI code review → your approval → squash merge**.
Tasks that don't block each other run in parallel. A task's plan is written once its blockers' plans are approved, and its code once they are merged.

## Setup

```sh
make build                        # → bin/smc (Go 1.25+)
brew install gh && gh auth login  # for repos on GitHub: PRs go through gh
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
notifications:         # desktop notifications from `smc serve`
  enabled: true
  usage_step: 5        # percent; 0 = no usage notifications
jira:                  # see "Jira (optional)"
  url: https://company.atlassian.net
  email: me@company.com
projects:
  - /path/to/smart-assistant
```

### Jira (optional)

For now this only lets you look up an issue from the terminal. Jira Cloud only.

1. Create an API token at [id.atlassian.com](https://id.atlassian.com) > Security.
2. Export it in the shell or service that runs smc: `export SMC_JIRA_TOKEN=...`. Don't put it in a config file; smc won't read it from there.
3. Add the `jira:` block above to the global config, with the email of the account that owns the token.
4. Test it: `smc jira CT-123` prints the issue, its link and the statuses it can move to. It changes nothing.

## A project

A project is a folder whose subfolders are git repos, plus a `.smc/` folder:

```
smart-assistant/
  backend/   frontend/          # repos (each with an origin on a code host)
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

`smc init` also writes `.smc/GUIDE.md`: point an AI at it ("read .smc/GUIDE.md and set this project up with me") and it walks you through the config and the gantt. Run `smc check <project>` to validate. It also checks that each repo's code host is supported and that you are logged in to it.

Edit, add or remove task files any time. A plan that isn't coded yet is redone when its task or a blocker's plan changes.

### Code hosts

The tool picks each repo's code host from its `origin` address, so one project can mix hosts. GitHub (github.com) works today. Bitbucket Cloud (bitbucket.org) is recognized but not supported yet: tasks on such a repo go to "needs you", and other repos carry on.

If `origin` uses an SSH alias, such as `git@work-github:me/repo.git`, or another address the tool doesn't know, name the host in `project.yaml`:

```yaml
repos:
  backend:
    host: github   # or bitbucket
```

`project.yaml` is read at start: restart `smc` after changing it, then retry the stuck task.

## Run

```sh
smc serve                    # every project + web page at http://127.0.0.1:7777
smc run <project>            # one project, in the terminal
smc status | show | approve | decline [-m] | retry [-m] | cancel   # terminal approvals
```

On the web page: approve or edit plans, approve PRs (ask for changes with normal PR comments, then decline), retry or cancel stuck tasks, read the logs, and see reports.

When you decline, your note wins over the step's default rules and is read literally ("5 lines" means the whole plan is 5 lines). Every later step and AI review sees it. The task page keeps every plan version and what caused it; "Start from" loads an old version back into the editor.

`project.yaml` sets the checks per repo, the commit format (`{id} - {title} - {summary}`), retry limits, the model per step, and `approvals: {plan: auto, code: auto}` to skip your gates.

Stop with Ctrl-C at any time. Running it again continues where it stopped.

## Notifications

While `smc serve` runs, it shows a desktop notification (macOS and Linux) when:

- tasks start needing you: a plan or PR to approve, stuck, or can't be scheduled. Tasks within a few seconds share one notification.
- a whole gantt is finished: every task is merged or cancelled.
- work pauses on the Claude usage limit (with the time it continues), and when it resumes.
- Claude usage passes another `usage_step` percent of the 5-hour or the weekly limit.

What already waits for you when smc starts is not repeated.

`smc notify-test` sends a sample, or prints why it can't. Linux needs `notify-send` (package `libnotify-bin` or `libnotify`). On macOS, if the command succeeds but nothing shows, allow notifications for Script Editor in System Settings → Notifications.

## Safety

- Plan and review steps can only read. The coding step can edit only inside its task's worktree, and can run only the repo's check commands.
- `ANTHROPIC_API_KEY` is never passed to Claude Code, so work is billed to your subscription. A run stops if it starts using usage credits.
- `SMC_JIRA_TOKEN` is never read from a file, and never passed to Claude Code or to the repo's checks.
- The page listens on localhost only, and its forms need a per-run token.
