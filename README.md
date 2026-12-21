# smc-runner

Runs a gantt of coding tasks through Claude Code and stops only where a human is needed.

Each task goes: **plan → AI plan review → your approval → code → tests & lint → draft PR → AI code review → your approval → squash merge**.
Tasks that don't block each other run in parallel. A task's plan is written once its blockers' plans are approved, and its code once they are merged.

## Setup

```sh
make build                        # → bin/smc (Go 1.25+)
make install                      # → ~/go/bin/smc, to run it from any folder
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
  usage_pause_at: 0.6  # pause new steps when the 5h or 7d window reaches 60%; 0 = only at the limit itself
notifications:         # desktop notifications from `smc serve`
  enabled: true
  usage_step: 5        # percent; 0 = no usage notifications
jira:                  # see "Jira (optional)"
  url: https://company.atlassian.net
  email: me@company.com
bitbucket:             # see "Bitbucket Cloud"
  email: me@company.com   # default: jira.email
projects:
  - /path/to/smart-assistant
```

### Jira (optional)

Lets a task link to a Jira issue, so the AI gets the issue's title and description, and [moves the issue](#moving-the-issue) as the task moves. Jira Cloud only.

1. Create an API token at [id.atlassian.com](https://id.atlassian.com) > Security.
2. Export it in the shell or service that runs smc: `export SMC_JIRA_TOKEN=...`. Don't put it in a config file; smc won't read it from there.
3. Add the `jira:` block above to the global config, with the email of the account that owns the token.
4. Test it: `smc jira CT-123` prints the issue, its link and the statuses it can move to. It changes nothing.

Create a linked task from the project folder:

```sh
smc jira add CT-123 --repo backend   # writes .smc/tasks/CT-123.md
```

`--repo` can be left out if the project has one repo; `--project <dir>` picks another project folder. Or add `jira: CT-123` to the header of any task file. A linked task may have an empty body. If the body and the issue disagree, the AI is told that the task file wins.

- **When it's read:** when planning starts. Every later step uses that saved copy.
- **Edits in Jira:** smc looks again about every 5 minutes. If the title or description changed and the task isn't coded yet, it is re-planned; after that, the task page only shows a note. The page also shows the issue's status until the task is merged. (`smc run <project> <task>` looks for edits only when it plans.)
- **Jira is down:** a task that isn't planned yet waits and tries again by itself. Planned tasks carry on with the saved copy.
- **Anything you must fix** (no config, bad token, wrong key, no access): a task that isn't coded yet goes to "needs you" with the reason. Fix it, then retry. Changes to the `jira:` block work right away, but a new `SMC_JIRA_TOKEN` needs an smc restart before you retry.

#### Moving the issue

smc moves the linked issue at three points. The statuses are set per project, in `project.yaml`. These are the defaults:

```yaml
jira:
  start_status: In Progress   # when coding starts (not planning)
  review_status: In Review    # when the AI review approved the PR, also if you skip your own gate
  merged_status: "off"        # after the merge
```

Use your board's status names (upper or lower case doesn't matter), or `"off"` for no move. Restart smc after a change. Turning a move on later doesn't move the issues of tasks that already passed that point.

**The token acts as you, so the moves show up in Jira under your name.**

- **Once per task:** fix rounds, declines, retries and restarts never move the issue again.
- **Never back:** the start move only happens from a "to do" kind of status, and the review move never from a "done" kind. smc can't tell the order of the statuses in between: an issue you already put in "QA", say, goes to "In Review".
- **Several tasks on one issue** (in the same project, one per repo): it moves to the start status when the first one starts coding, to the review status when all got that far, and to the merged status when all are merged. Cancelled tasks don't count. While a task file can't be read, the last two wait.
- **The board doesn't allow the move:** the task page shows a warning with the statuses the issue can move to. smc doesn't try again, so move it by hand.
- **Jira is down or can't be read:** the task carries on and its page shows a note. smc keeps trying, also after a restart.

### Bitbucket Cloud

For repos on bitbucket.org. Company-hosted Bitbucket isn't supported.

1. At [id.atlassian.com](https://id.atlassian.com) > Security, create an **API token with scopes**, for the **Bitbucket** app, with these scopes:
   - `read:repository:bitbucket`
   - `read:pullrequest:bitbucket`
   - `write:pullrequest:bitbucket`
2. Export it in the shell or service that runs smc: `export SMC_BITBUCKET_TOKEN=...`. Don't put it in a config file; smc won't read it from there.
3. Set the email of the account that owns the token in the `bitbucket:` block above. Without it, smc uses `jira.email`.
4. Make sure `git push` works in the repo: git itself uses your own setup (SSH), not the token.
5. Run `smc check <project>`. It checks that the repo and its PRs can be read. It can't test the write scope without changing something.
6. Try it on a throwaway repo first, all the way through a merge.

smc doesn't wait for Pipelines builds: only the checks in `project.yaml` run before the PR. If a merge rule of the repo blocks the merge, the task goes to "needs you" with the reason.

## A project

A project is a folder whose subfolders are git repos, plus a `.smc/` folder:

```
smart-assistant/
  backend/   frontend/          # repos (each with an origin on a code host)
  .smc/
    project.yaml                # `smc init smart-assistant` writes a sample
    SPEC.md                     # optional: what the project is, for the project review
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
jira: CT-1738        # optional, see "Jira (optional)"
---
Add rate limiting to the login endpoint…
```

`smc init` also writes `.smc/GUIDE.md`: point an AI at it ("read .smc/GUIDE.md and set this project up with me") and it walks you through the config and the gantt. Run `smc check <project>` to validate. It also checks that each repo's code host is supported and that you are logged in to it (on Bitbucket, also that the repo can be read).

### Human tasks

Some work is not for the AI: applying a migration, a decision, a task a colleague does. Put it in the gantt as a human task, so the tasks after it wait for it:

```markdown
---
id: BE-12-apply
title: Apply migration
human: true
depends_on: [BE-12]
jira: BE-12          # optional: only a link, smc never reads or moves it
---
1. Run the migration of BE-12 on the database.
2. Refresh the schema file in the backend repo and push it.
```

- The body is the instructions for the human, and is required. `repo` is optional and only shown.
- Its turn comes when all its blockers are **merged** (or done, for human blockers). Then it shows as "needs you", with a desktop notification.
- Nobody but you can tell that it is done: press **Mark done** on its page, or run `smc done <project> <task>`. Approvals set to `auto` don't skip it.
- The tasks after it don't start before that, not even their plans. Their planner is told what the instructions were.
- smc runs nothing for it: no AI, no worktree, no PR.

Edit, add or remove task files any time. A plan that isn't coded yet is redone when its task, its Jira issue or a blocker's plan changes.

### Code hosts

The tool picks each repo's code host from its `origin` address, so one project can mix hosts. GitHub (github.com) and Bitbucket Cloud (bitbucket.org, see [its setup](#bitbucket-cloud)) are supported. Tasks on any other host go to "needs you", and other repos carry on.

If `origin` uses an SSH alias, such as `git@work-github:me/repo.git`, or another address the tool doesn't know, name the host in `project.yaml`:

```yaml
repos:
  backend:
    host: github   # or bitbucket
```

A repo whose PRs go to another branch than the project's `base_branch` names it the same way:

```yaml
base_branch: main
repos:
  frontend:
    base_branch: dev   # this repo's PRs target and merge into dev
```

If a repo's own `CLAUDE.md` or `AGENTS.md` files are written for another workflow, keep the AI from loading them:

```yaml
repos:
  backend:
    skip_claude_md: true   # no step loads the instruction files inside this repo
```

Files above the repo, such as a `CLAUDE.md` in the project folder or your own in `~/.claude`, still load. The AI can still open the skipped files like any other file if it goes looking; it just isn't given them as instructions.

`project.yaml` is read at start: restart `smc` after changing it, then retry the stuck task.

## Run

```sh
smc serve                    # every project + web page at http://127.0.0.1:7777
smc run <project>            # one project, in the terminal
smc pause | resume <project> # stop starting new work; go on (also while smc serve runs)
smc status | show | approve | decline [-m] | retry [-m] | cancel   # terminal approvals
smc done <project> <task>    # mark a human task as done
smc review <project> [n]     # ask for a review of the whole project; with a number, print that review
```

**A new project starts paused.** Its page shows the gantt and any problems, such as an unknown dependency, and nothing runs until you press **Start** (or use `smc resume`). You can add, edit and remove task files meanwhile. `smc run` starts a new project right away, the whole project even if you name one task. A project that already has a history isn't paused by an upgrade.

**Pause** on a project's page is a brake: nothing new starts, not even a merge. What already runs finishes and is saved: an AI step, or the checks with the push and draft PR after them. Then each task stops, and after **Resume** it goes on exactly where it was. You can still approve, decline, retry and cancel; approvals are picked up after Resume. The pause survives a restart, and other projects keep running. `smc run` on a project you paused says so and stops, unless you asked for a [project review](#project-review). A pause at the very moment of a merge can come too late for that merge.

On a public repo, plans (in the PR description) and AI reviews (PR comments) are public too.

On the web page: approve or edit plans, approve PRs (ask for changes with normal PR comments, then decline), retry or cancel stuck tasks, read the logs, and see reports. Above the gantt, a strip counts the tasks (merged, running, need you, waiting, not started) and shows your Claude usage, with a line on each bar where smc pauses. While work is paused on the usage limit, a banner there says when it continues. Pages update by themselves as soon as something happens. The top bar says "live" while that works, and "reconnecting" while the page can't reach smc; it catches up by itself once smc is back.

While an AI step runs, the task's page shows what Claude is doing right now, one line per action: the files it reads and edits, the commands it runs, what it thinks, and what it says. Times are when your browser first saw the line; lines from before you opened the page, or from while its tab was hidden, have none. "full log" opens the whole log. The thinking shown there and in the full log is a summary written by Claude Code, not Claude's full thoughts, and it's missing when Claude Code sends none.

A project's page shows a gantt with one row per task, including its Jira and PR links. Left of the "now" line is what the task did, right of it what it is doing, whether it needs you, or what it waits for before it starts. Hover over a bar for its times, and zoom to the last 1h, 6h, 24h or everything. A grey band is time when smc wasn't running.

A waiting task says why: "codes after CT-103" (its own plan is ready), "after CT-103" (not planned yet), "Claude limit, until 15:45" or "waiting for a free slot". "+2" means two more tasks hold it up. A task that is stuck or needs you says how many unfinished tasks wait for it, directly or through others: "stuck · blocks 2". Hover over a task, or reach it with Tab, to see arrows from the tasks it depends on and to the tasks that depend on it.

When you decline, your note wins over the step's default rules and is read literally ("5 lines" means the whole plan is 5 lines). Every later step and AI review sees it. The task page keeps every plan version and what caused it; "Start from" loads an old version back into the editor.

`project.yaml` sets the checks per repo, the commit format (`{id} - {title} - {summary}`), the retry limits (`retries: {plan_review: 3, code_fix: 3, conflicts: 3}`), the model per step, and `approvals: {plan: auto, code: auto}` to skip your gates.

`conflicts` is how many times the AI may resolve a task's merge conflicts since you last approved or retried it; then the task goes to "needs you". Automatic approval doesn't reset the count. A hint you give with a retry also reaches the conflict step.

Stop with Ctrl-C at any time. Running it again continues where it stopped.

`smc version` shows which commit you run. To go back to an older one: `git checkout <commit> && make install`. If a newer smc changed the format of a project's `state.db`, an older one refuses to open that project instead of damaging it.

## Project review

The AI review of a task sees only that task, so it can't see flaws between tasks. A project review reads the merged code of every repo, with the whole gantt in view, and reports what doesn't fit together.

Press **Review project** on the project's page at any time: while tasks run, while the project is paused, or after the gantt finished. Or use the terminal:

```sh
smc review <project>      # asks for a review and prints its number
smc review <project> 3    # prints review 3: its status, summary and findings
```

While a review is asked for or running, the button shows for how long, or what the review waits for. When it ends, a banner above the gantt says what it found, until you open the review, and `smc serve` sends a desktop notification.

"reviews" on the project's page lists all reviews. A review's page shows its summary, its log and the findings, most severe first. For each finding you can:

- **Make task:** choose the id (by default `<PREFIX>-R<review>-<finding>`, with the most common id prefix of the project), the title, the repo and `depends_on`. It writes `.smc/tasks/<id>.md`: what is wrong, where, what to change, and which review found it. An id that is or was in use is refused. **The new task starts by itself, like any other, unless the project is paused.**
- **Dismiss** it, with a note if you like. Dismissed findings are listed at the bottom, and you can reopen them.

How it works:

- **Who runs it:** a running `smc serve` or `smc run <project>`, or the next one you start. One review at a time per project. It counts against the step limits and waits while work is paused on the Claude usage limit. It also runs while you have the project paused.
- **The spec:** write `.smc/SPEC.md` to say what the project is, how its repos fit together, what matters most, and what is out of scope. `smc init` writes a template: fill it in, because the review gets the file as it is. smc never changes it, and without it the review still runs.
- **What it reads:** each repo's base branch as it is on `origin`, in a temporary checkout in `.smc/review/`. It can only read. It also gets the task files and the findings of earlier reviews, so it doesn't repeat them.
- **Model:** `fable`, with 60 turns and a $10 budget. Change it under `steps:` in `project.yaml`:

  ```yaml
  steps:
    project_review:
      model: opus
  ```

- **Prompt:** `.smc/prompts/project-review.md` replaces the built-in one.
- **Findings stay on this computer.** They are saved in the project's `state.db` and are never sent to the code host, put in a PR, or given to the steps that work on tasks. Only the next project review sees them. The exception is a finding you make into a task: that task goes through the normal flow, so its plan and PR can be public.
- **If it fails** or smc stops during it, the review is marked failed with the reason. Ask for a new one.

Its cost has its own line in the report, and its log is in `.smc/logs/_review/<n>/`.

## Notifications

While `smc serve` runs, it shows a desktop notification (macOS and Linux) when:

- tasks start needing you: a plan or PR to approve, stuck, or can't be scheduled. Tasks within a few seconds share one notification.
- a whole gantt is finished: every task is merged or cancelled.
- a [project review](#project-review) ends, with how many things it found.
- work pauses on the Claude usage limit (with the time it continues), and when it resumes.
- Claude usage passes another `usage_step` percent of the 5-hour or the weekly limit.

What already waits for you when smc starts is not repeated.

`smc notify-test` sends a sample, or prints why it can't. Linux needs `notify-send` (package `libnotify-bin` or `libnotify`). On macOS, if the command succeeds but nothing shows, allow notifications for Script Editor in System Settings → Notifications.

## Safety

- Plan and review steps can only read. The coding step can edit only inside its task's worktree, and can run only the repo's check commands.
- `ANTHROPIC_API_KEY` is never passed to Claude Code, so work is billed to your subscription. A run stops if it starts using usage credits.
- Only your own PR comments reach the AI: on GitHub those of your `gh` login, on Bitbucket those of the account that opened the PR. Other people's are ignored, so strangers can't steer it on a public repo.
- `SMC_JIRA_TOKEN` and `SMC_BITBUCKET_TOKEN` are never read from a file, and never passed to Claude Code, the repo's checks, `git` (so its hooks don't see them) or `gh`.
- The page listens on localhost only, and its forms need a per-run token.
