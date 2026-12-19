# smc-runner

Go tool that runs a gantt of coding tasks through Claude Code, with human approval gates. `README.md` explains what it does.

## Layout
- `cmd/smc`: the CLI. `guide.md` is copied into projects by `smc init`.
- `internal/claude`: runs one `claude -p` step and parses its stream-json.
- `internal/pipeline`: moves one task through its states (plan, review, code, checks, PR, merge).
- `internal/scheduler`: decides which tasks can move, for every project. Also the actions behind approve, decline, retry and cancel.
- `internal/web`: the localhost web page (`html/template`, embedded assets, plain JS).
- `internal/{config,task,state,git,github}`: project config, task files, SQLite state, git and `gh` calls.
- `prompts/`: built-in step prompts.

## Commands
- `make test`: all tests.
- `make vet`: go vet, and fails on files that aren't gofmt'd.
- `make fmt`: formats the code.

## Rules
- Keep it simple: standard library first, no new dependencies unless the task asks for one. The code must build with Go 1.25.
- Short comments that say why, not what. Match the style around you.
- Every behavior change gets a test. Tests never call the real `claude`, `gh` or network: use the fakes in the existing `_test.go` files.
- Go owns order, state, retries and approvals. Don't move those decisions into prompts.
- A task must survive a restart at any point: save state before moving on, and make steps safe to repeat.
- If an older smc would misread or lose saved data after your change, bump `state.DataVersion` (see its comment).
- When you change commands, config keys or task fields, update `README.md` and `cmd/smc/guide.md` too.
- Must work on macOS and Linux.

## Security
- Plan and review steps stay read-only. The code step edits only its worktree and runs only allowed commands. Never use `bypassPermissions`.
- PR text from anyone but the logged-in user is never passed to a step.
- The web page stays on localhost, and every POST needs the token.
- This repo is public: no personal paths, emails, tokens or private notes in code, tests, plans or PR text.
