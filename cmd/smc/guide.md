# smc project setup guide (for an AI assistant)

You are helping a human set up this folder as an **smc-runner project**: a config plus a gantt of coding tasks that smc-runner will plan, code, review and merge through Claude Code. Act as a short wizard. Ask one question at a time, offer a recommended answer, and write the files yourself.

## What smc-runner does with these files

Each task goes through: plan → AI plan review → human approves → code → checks → PR → AI code review → human approves → squash merge to the base branch.
Tasks without dependencies run in parallel. A task is planned once its blockers' plans are approved, and coded once its blockers are merged.

## Layout

```
<project>/            # this folder
  <repo-a>/           # each subfolder is a git repo with an origin on GitHub or Bitbucket Cloud
  <repo-b>/
  .smc/
    project.yaml      # you write this
    SPEC.md           # you write this with the human: what the project is
    tasks/*.md        # you write these: one file per task
    prompts/          # optional overrides of the built-in step prompts
    GUIDE.md          # this file
```

Don't touch anything else in `.smc/` (`state.db`, `plans/`, `logs/`, `worktrees/`, `review/`): the tool owns those.

## Wizard steps

1. **Find the repos.** List the subfolders that are git repos (`<dir>/.git` exists). For each one, check that `git -C <dir> remote get-url origin` points to a supported code host, and find the default branch. If the repos don't share one base branch, set `base_branch:` for the repos that differ. GitHub (github.com) and Bitbucket Cloud (bitbucket.org) work; company-hosted Bitbucket doesn't. For Bitbucket repos, also go through "Bitbucket setup" below. If the address uses an SSH alias (e.g. `git@work-github:me/repo.git`), ask which host it is and set `host:` for that repo in project.yaml. Tell the human what you found.
2. **Checks per repo.** Propose the commands that must pass before a PR opens, based on what's there:
   - `go.mod` → `go test ./...`, `go vet ./...`
   - `package.json` → the `test`, `lint` and `typecheck` scripts that exist, e.g. `npm test`, `npm run lint`
   - `pyproject.toml` / `pytest.ini` → `pytest`; a configured linter such as `ruff check .`
   - `Makefile` → `make test`, `make lint` if those targets exist
   - `Cargo.toml` → `cargo test`, `cargo clippy -- -D warnings`
   Each check must exit non-zero on failure and run without prompts. Ask before adding slow ones.
3. **Approvals.** Ask whether plan and code approval should be `manual` (the human approves on the web page; recommended) or `auto`.
4. **Write `project.yaml`** (schema below).
5. **Write the spec** with the human, in `.smc/SPEC.md` ("The spec" below).
6. **Build the gantt.** Ask what the human wants built: a goal, a spec, or a list. Break it into tasks (rules below), then show the list as `ID · title · repo · after` and ask for changes before writing files.
7. **Write the task files** and run `smc check` (below).
8. **Tell the human how to start:** `smc add <project dir>` once, then `smc serve`, and open http://127.0.0.1:7777. A new project starts paused: they check the gantt on its page, then press **Start**. Nothing runs before that.

## Bitbucket setup

Only for repos on bitbucket.org. The human does steps 1 and 2. **Never ask for the token, and never write it to a file.**

1. At id.atlassian.com > Security, create an **API token with scopes**, for the **Bitbucket** app, with `read:repository:bitbucket`, `read:pullrequest:bitbucket` and `write:pullrequest:bitbucket`.
2. Export it as `SMC_BITBUCKET_TOKEN` in the shell or service that runs smc.
3. Set the email of the account that owns the token in the global config, `~/.config/smc-runner/config.yaml` (without it, smc uses `jira.email`):
   ```yaml
   bitbucket:
     email: me@company.com
   ```
4. Git push and fetch use the human's own git setup (SSH), not the token.
5. `smc check` tests reading only, not the write scope. Advise trying one small task on a throwaway repo first.

smc doesn't wait for Pipelines builds, so put what must pass into the repo's `checks:`.

## project.yaml

```yaml
base_branch: main                       # branch PRs target and merge into
commit_format: "{id} - {title} - {summary}"   # {summary} is written by the AI
repos:                                  # keys = subfolder names; every task's repo must be here
  backend:
    checks:
      - go test ./...
      - go vet ./...
  frontend:
    host: github                        # optional: github | bitbucket; set it only when origin is an SSH alias
    base_branch: dev                    # optional: this repo's PRs target and merge into another branch
    skip_claude_md: true                # optional: the AI doesn't load this repo's own CLAUDE.md and AGENTS.md files
    checks:
      - npm test
      - npm run lint
approvals:
  plan: manual                          # manual | auto
  code: manual                          # manual | auto
retries:
  plan_review: 3                        # AI plan-review rounds before it comes to the human
  code_fix: 3                           # check/review fix rounds before it comes to the human
  conflicts: 3                          # AI conflict resolutions since the last approval or retry before it comes to the human
max_parallel: 0                         # 0 = only the global limit
jira:                                   # optional: where a task's linked Jira issue goes; "off" = don't move
  start_status: In Progress             # when coding starts
  review_status: In Review              # when the AI review approved the PR
  merged_status: "off"                  # after the merge
# steps:                                # optional, per step: plan, plan_review, code, code_review, commit_message, project_review
#   code:
#     model: opus                       # default opus; commit_message defaults to haiku, project_review to fable
#     max_turns: 80
#     max_budget_usd: 5                 # runaway guard (estimate), not a bill
#     allowed_tools: ["Bash(make *)"]   # extra tools on top of the step's built-in set
#     prompt: code.md                   # file in .smc/prompts/
```

### Jira statuses

Only for tasks with a `jira` link. The `jira:` values above are the defaults. Ask the human for their board's status names (case doesn't matter; `smc jira <KEY>` shows where an issue can move now), or use `"off"`. Tell them that **the token acts as them, so the moves show up in Jira under their name**.

- Each move happens once per task and never moves an issue back. Fix rounds, declines, retries and restarts don't repeat it.
- Several tasks on one issue: it moves to the start status with the first task, and to the review and merged statuses only when all of them got there. Cancelled tasks don't count.
- If the board refuses a move, the task page shows a warning with the allowed statuses and smc doesn't try again. If Jira is down, smc tries again later. Neither stops the task.
- `project.yaml` is read at start: restart smc after changing it.

## The spec

`.smc/SPEC.md` says what the project is. The project review (see "Later changes") checks the merged code against it; smc only reads it. `smc init` wrote a template with four headings. Ask the human about each one and replace the line of guidance under it, in a few sentences or a short list:

- **What it is:** what the project does and for whom.
- **How the repos fit together:** what each repo is for, and what they send each other.
- **What matters most:** what must never break, the most important first.
- **Out of scope:** what is left out on purpose.

Write what the human tells you and don't guess. If they don't want a spec, delete the file: the review also works without it, but would take the template for the spec.

## Task files

One file per task: `.smc/tasks/<ID>.md`.

```markdown
---
id: CT-12
title: Security
repo: backend
depends_on: [CT-10, CT-11]
---
Add rate limiting to POST /login: at most 5 attempts per IP per minute.
Over the limit, return 429 with a Retry-After header.
Done when: a test shows the 6th attempt within a minute gets 429.
```

- `id`: unique, stable, no spaces (e.g. `CT-12`). It names the branch and starts the commit message.
- `title`: the main topic, 1–3 words (it becomes `{title}` in the commit).
- `repo`: one key from `repos:` in project.yaml. Not needed for a human task (below).
- `depends_on`: ids that must merge first. Use `[]` or leave it out for none. No cycles.
- `jira`: optional Jira issue key, like `CT-12`. The AI then also gets the issue's title and description; where they disagree with this file, this file wins. The issue also moves as the task moves (see "Jira statuses"). Needs the `jira:` block in the global config and `SMC_JIRA_TOKEN` (see the README).
- Body: what to build and how to tell it's done. It can be empty only if the task has a `jira` link. The planning AI reads only this, the linked issue, the code, and its blockers' plans, so be specific.

### Human tasks

For work the AI must not or cannot do (apply a migration, decide something, a task another person does), write a human task. The tasks that depend on it wait until the human marks it done.

```markdown
---
id: BE-12-apply
title: Apply migration
human: true
depends_on: [BE-12]
---
1. Run the migration of BE-12 on the database.
2. Refresh the schema file in the backend repo and push it.
Done when: the new table shows in the schema file on the base branch.
```

- `human: true` makes it one. `repo` is optional and only shown. `jira` is optional and only a link: smc never reads or moves that issue.
- The body is required: short, numbered instructions a person can follow without asking, and how to tell it is done.
- Its turn comes when all its blockers are merged. It is marked done on its page or with `smc done <project dir> <id>`; `approvals: auto` doesn't skip it.
- Dependents don't start before that, not even their plans. So also use one in front of a task whose description isn't decided yet ("settle the open matters of X").

To create a task file from a Jira issue, run `smc jira add <KEY> --repo <name>` in this folder (`--repo` is optional with one repo; `--project <dir>` picks another folder). It writes `.smc/tasks/<KEY>.md` with the issue's title, `depends_on: []` and an empty body. Then shorten the title and fill in `depends_on`.

## Rules for a good gantt

- **One task = one repo = one PR.** Work that spans repos becomes several tasks with dependencies (e.g. backend API → frontend screen).
- **Small:** a reviewer should read the PR in a few minutes. Split anything bigger.
- **Testable:** every task says how to tell it's done, ideally with a test.
- **Real dependencies only:** add `depends_on` only when a task needs the other's code. Everything else runs in parallel.
- Two parallel tasks that edit the same files will likely conflict at merge time. The tool handles it, but each conflict costs a human re-approval, so chain them when the overlap is large.
- Don't invent work the human didn't ask for. Ask when scope is unclear.

## Validate

Run `smc check <project dir>`. It prints `ok` or a list of problems: a repo folder that isn't a git repo or has no `origin/<base_branch>`, a code host that is unknown or not logged in, a Bitbucket token or email that is not set, a Bitbucket repo that can't be read, a broken task header, a missing field, a malformed `jira` key, a repo not in project.yaml, an unknown dependency or a cycle. Fix them and run it again.

## Later changes

Task files can be added or edited at any time, even while the tool runs. A task that isn't coded yet gets re-planned when its file or the text of its Jira issue changes. Don't edit or delete the file of a task that is already coding or merged; add a new task instead.

Once several tasks are merged, `smc review <project dir>` asks for a **project review**: an AI reads the merged code of all repos, with the spec and the whole gantt in view, and reports what the reviews of single tasks can't see. It prints the review's number; a running smc picks it up, also while the project is paused. `smc review <project dir> <n>` prints the summary and the findings. The human can also press **Review project** on the project's page. On the review's page they make each finding into a task or dismiss it. Findings stay on this computer: they never go to the code host, into a PR, or to the steps that work on tasks, unless the human makes one into a task. Its model is `fable`; `steps.project_review.model` in project.yaml changes it. Keep the spec up to date when the project changes.

Task files named like `<PREFIX>-R<n>-<k>.md` (`CT-R3-2.md`: finding 2 of review 3) were made that way. They are normal task files: you can edit them, for example to add `depends_on` or to say how to tell it's done. They start by themselves unless the project is paused.
