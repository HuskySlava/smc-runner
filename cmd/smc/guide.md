# smc project setup guide (for an AI assistant)

You are helping a human set up this folder as an **smc-runner project**: a config plus a gantt of coding tasks that smc-runner will plan, code, review and merge through Claude Code. Act as a short wizard. Ask one question at a time, offer a recommended answer, and write the files yourself.

## What smc-runner does with these files

Each task goes through: plan → AI plan review → human approves → code → checks → PR → AI code review → human approves → squash merge to the base branch.
Tasks without dependencies run in parallel. A task is planned once its blockers' plans are approved, and coded once its blockers are merged.

## Layout

```
<project>/            # this folder
  <repo-a>/           # each subfolder is a git repo with an origin on a code host (only GitHub works for now)
  <repo-b>/
  .smc/
    project.yaml      # you write this
    tasks/*.md        # you write these: one file per task
    prompts/          # optional overrides of the built-in step prompts
    GUIDE.md          # this file
```

Don't touch anything else in `.smc/` (`state.db`, `plans/`, `logs/`, `worktrees/`): the tool owns those.

## Wizard steps

1. **Find the repos.** List the subfolders that are git repos (`<dir>/.git` exists). For each one, check that `git -C <dir> remote get-url origin` points to a supported code host, and find the default branch. Only GitHub works for now; Bitbucket is recognized but not supported yet. If the address uses an SSH alias (e.g. `git@work-github:me/repo.git`), ask which host it is and set `host:` for that repo in project.yaml. Tell the human what you found.
2. **Checks per repo.** Propose the commands that must pass before a PR opens, based on what's there:
   - `go.mod` → `go test ./...`, `go vet ./...`
   - `package.json` → the `test`, `lint` and `typecheck` scripts that exist, e.g. `npm test`, `npm run lint`
   - `pyproject.toml` / `pytest.ini` → `pytest`; a configured linter such as `ruff check .`
   - `Makefile` → `make test`, `make lint` if those targets exist
   - `Cargo.toml` → `cargo test`, `cargo clippy -- -D warnings`
   Each check must exit non-zero on failure and run without prompts. Ask before adding slow ones.
3. **Approvals.** Ask whether plan and code approval should be `manual` (the human approves on the web page; recommended) or `auto`.
4. **Write `project.yaml`** (schema below).
5. **Build the gantt.** Ask what the human wants built: a goal, a spec, or a list. Break it into tasks (rules below), then show the list as `ID · title · repo · after` and ask for changes before writing files.
6. **Write the task files** and run `smc check` (below).
7. **Tell the human how to start:** `smc add <project dir>` once, then `smc serve`, and open http://127.0.0.1:7777.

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
    checks:
      - npm test
      - npm run lint
approvals:
  plan: manual                          # manual | auto
  code: manual                          # manual | auto
retries:
  plan_review: 3                        # AI plan-review rounds before it comes to the human
  code_fix: 3                           # check/review fix rounds before it comes to the human
max_parallel: 0                         # 0 = only the global limit
# steps:                                # optional, per step: plan, plan_review, code, code_review, commit_message
#   code:
#     model: opus                       # default opus; commit_message defaults to haiku
#     max_turns: 80
#     max_budget_usd: 5                 # runaway guard (estimate), not a bill
#     allowed_tools: ["Bash(make *)"]   # extra tools on top of the step's built-in set
#     prompt: code.md                   # file in .smc/prompts/
```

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
- `repo`: one key from `repos:` in project.yaml.
- `depends_on`: ids that must merge first. Use `[]` or leave it out for none. No cycles.
- `jira`: optional Jira issue key, like `CT-12`. The AI then also gets the issue's title and description; where they disagree with this file, this file wins. Needs the `jira:` block in the global config and `SMC_JIRA_TOKEN` (see the README).
- Body: what to build and how to tell it's done. It can be empty only if the task has a `jira` link. The planning AI reads only this, the linked issue, the code, and its blockers' plans, so be specific.

To create a task file from a Jira issue, run `smc jira add <KEY> --repo <name>` in this folder (`--repo` is optional with one repo; `--project <dir>` picks another folder). It writes `.smc/tasks/<KEY>.md` with the issue's title, `depends_on: []` and an empty body. Then shorten the title and fill in `depends_on`.

## Rules for a good gantt

- **One task = one repo = one PR.** Work that spans repos becomes several tasks with dependencies (e.g. backend API → frontend screen).
- **Small:** a reviewer should read the PR in a few minutes. Split anything bigger.
- **Testable:** every task says how to tell it's done, ideally with a test.
- **Real dependencies only:** add `depends_on` only when a task needs the other's code. Everything else runs in parallel.
- Two parallel tasks that edit the same files will likely conflict at merge time. The tool handles it, but each conflict costs a human re-approval, so chain them when the overlap is large.
- Don't invent work the human didn't ask for. Ask when scope is unclear.

## Validate

Run `smc check <project dir>`. It prints `ok` or a list of problems: a repo folder that isn't a git repo or has no `origin/<base_branch>`, a code host that is unknown, not supported yet or not logged in, a broken task header, a missing field, a malformed `jira` key, a repo not in project.yaml, an unknown dependency or a cycle. Fix them and run it again.

## Later changes

Task files can be added or edited at any time, even while the tool runs. A task that isn't coded yet gets re-planned when its file or the text of its Jira issue changes. Don't edit or delete the file of a task that is already coding or merged; add a new task instead.
