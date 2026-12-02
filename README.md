# job

A CLI for running and tracking background jobs with logging, history and dependencies.

## Features

- Run commands as background jobs with persistent logging
- Track job status, exit codes, and output across terminal sessions
- Express dependencies between jobs
- Save and replay job workflows as named sequences
- Notify on job completion

## Installation

See the [Releases](../../releases) page, or build from source (requires Go 1.26+):

```sh
go install .
```

## Quick Start

```sh
# Run a command in the background
job run <command>
job run -- <command>
# Run a command in a specific directory
job run --cwd <dir> -- <command>
# Run in the background and tail its output
job run -w -- <command>
# Run a command after another job has completed
job run -a <key> -- <command>
# Run a command after another job has completed successfully
job run -A <key> -- <command>
# Retry a previous job (supports other `run` flags)
job retry <key>

# List jobs (defaults to running jobs, all jobs otherwise)
job list
# Continuously watch jobs and their dependency workflows
job watch
# Show details about a job
job show <key>
# Show output of a job
job log <key>
# Show log file of a job
job log -p <key>

# Stop a running/pending job
job stop <key>
# Block until a job completes, then print its key and exit code
job wait <key>
# Print existing logs and follow output until the job completes
job wait --watch <key>
# Delete one or more completed jobs
job rm <key>...
```

Special keys refer to jobs by recency instead of by name, scoped to the current context by default (pass `--any` to reach across all contexts; see [Context](#context)):
- `.` — the most recently started job, of any status
- `+` / `_` / `=` — the most recent running / blocked / completed job (errors if none matches)

You can also omit the key for `job log`, `job show`, and `job stop` to default to the last running job, and for `job retry` to default to the last completed job — falling back to `.` if no job of that status exists. `job rm` accepts explicit key or alias arguments; with no arguments, it reads whitespace-separated job keys from stdin.

Run `job --help` or `job <command> --help` for full usage.

`job wait --watch` (or `-w`) streams a single job's log to stdout and prints
its completion summary to stderr, preserving the usual `wait` exit code.
It accepts at most one key; omit the key to use the last running job, falling
back to `.` if none is running. Plain `job wait` still accepts multiple keys.
Ctrl-C stops watching; the job keeps running.

### Watch dashboard

`job watch` opens a read-only live view of jobs and dependency workflows. It
uses the current context by default; pass `--since` to include recent history.
Use `q` or Ctrl-C to exit.

```sh
job watch --since 1h
```

## Concepts

### Job keys

Every job gets a unique key of the form `{unix_ts}_{8hex}_{program}` (e.g. `1712912345_a3f1c8d2_make`). The special key `.` refers to the most recently started human-initiated job in the current context (or globally with `--any`).

Pass `--automated` to `run` to mark a job as automated; those jobs are never a match for `.` or the `+`/`_`/`=` symbols. Useful for scripts and scheduled tasks.

Key resolution order:
1. `.` is the most recent job, scoped to the current context (or globally with `--any`)
2. `+` / `_` / `=` is the most recent running / blocked / completed job, same scoping (hard error if none matches)
3. Exact key or alias match (alias lookup is context-scoped; a full generated key is unique and always resolves globally)
4. Substring match on command, same scoping (active jobs preferred)
5. Prefix match on key (always global: it matches the unique generated key, which context can't disambiguate)

### Dependencies

Jobs can be chained so that one starts only after another finishes.

```sh
job run -- make build
job run -A . -- make test    # run 'make test' only if 'make build' exits 0
job run -a . -- deploy       # run 'deploy' after 'make test' regardless of exit code
```

Use `-a`/`-A` multiple times to specify multiple dependencies. A job whose `--after-success` dependency fails is marked `dep_failed` without running.

### Context

Context resolvers scope jobs to a workspace. Resolution (`.`, `+`/`_`/`=`, aliases, substring matches, and `-a`/`-A` dependency chaining) is scoped to the current context by default; pass `--any` to reach across all contexts instead.

For listings, `--context <regex>` selects matching contexts across workspaces. Anchor both ends for an exact context. It can be combined with the command `--filter`.

Listing results can be passed directly to `rm` for bulk cleanup:

```sh
job list --older-than 30d -n 0 --keys | job rm --yes
```

Spaces, tabs, and newlines all separate keys on stdin. `--yes` is required because piped stdin cannot be used for interactive confirmation.

`run`, `retry`, and `seq run` accept `--cwd [dir]` to run in a specific directory; omitting the argument uses the current directory. See `contrib/` for resolver examples.

Agent-launched jobs can be isolated from your default view by listing an agent-aware context resolver before workspace resolvers.

When `job` detects Claude Code through `CLAUDECODE`, `CLAUDE_CODE`, or `CLAUDE_CODE_SESSION_ID`, or Codex through `CODEX_THREAD_ID`, `show` and `list` default to JSON so the agent can consume their output without remembering `--json`. Set `JOB_AGENT=1` to enable the same behavior for another agent. An explicit output choice wins: use `--json=false` for human-readable output, while `list --keys` continues to print one key per line.

### Sequences

Sequences are TOML files in `$XDG_CONFIG_HOME/job/sequences/` (normally
`~/.config/job/sequences/`), or `$JOB_CONFIG_DIR/sequences/`. The filename
without `.toml` is the sequence name.

Capture jobs and their upstream dependencies, or write a file yourself:

```sh
job seq save .                      # print TOML; accepts multiple job keys
job seq save . --output ~/.config/job/sequences/ci.toml
job seq run ci
```

`save` preserves commands, directories, and dependencies. Use `--force` to
replace an existing output file. Source jobs can be deleted afterward.

```toml
version = 1

[[steps]]
id = "build"
command = ["make", "build"]

[[steps]]
id = "test"
run = "make test > test-results.txt"
after_success = ["build"]
```

Each step has a unique `id` and either `command` (literal arguments) or `run`
(passed to `sh -c`). Dependencies reference step IDs: `after_success` requires
success; `after` waits regardless of exit code. Each run creates fresh job keys.

Set `cwd` at the sequence or step level (absolute paths, `~`, `~/...`, or
`$VAR` / `${VAR}` references that expand to an absolute path); otherwise the
invocation directory is used. `--cwd [dir]` overrides all steps. `automated`
defaults to `true` and can also be set at either level.

```sh
job seq list
job seq show ci --verbose           # include directories and automation settings
job seq schema                     # JSON Schema with field descriptions
job seq validate ./ci.toml          # validate a file, or omit to validate all
```

`show` and `run` use installed names. Delete the file to remove a sequence.
Existing database-backed sequences are not loaded or migrated.

### Notifications

Notifiers are programs invoked on job completion. Each is called with a JSON object on stdin:

```json
{"key":"…","command":"…","rc":0,"elapsed":"1m23s"}
```

Two delivery modes are available: `always` (fires unconditionally) and `explicit` (fires only when `--notify`/`-n` is passed to `run`). Configure notifiers in `config.toml`; see [Configuration](#configuration) for details.

## Configuration

Config file: `$XDG_CONFIG_HOME/job/config.toml` (override with `$JOB_CONFIG_DIR`).

```toml
[list]
# Default max completed jobs shown by 'job list' (0 means unlimited)
limit = 20

[context]
# Scripts executed in the job's working directory; first one that exits 0 and
# prints non-empty output wins. Falls back to hostname.
resolvers = [
  "$HOME/.local/bin/context-git",
  "tmux_session",
]

# One or more notifier programs. Each is invoked with a JSON object on stdin:
# {"key":"…","command":"…","rc":0,"elapsed":"1m23s"}
[[notifier]]
program = "notify-send"
notify  = "always"    # "always" | "explicit" (default; requires -n)
timeout = "2s"        # optional; defaults to 2s

[[notifier]]
program = "osascript -e 'display notification …'"
notify  = "explicit"
timeout = "5s"
```

Unknown settings and invalid values are rejected when any command starts. List
limits must be non-negative, notifier programs must be non-empty, and notifier
modes must be `always` or `explicit`. Notifiers run sequentially; each has a
2-second default timeout. Failures are recorded in `$JOB_STATE_DIR/notifier.log`
without changing the command's result; per-job command logs remain unchanged.

**Environment variables:**

| Variable | Default | Description |
|----------|---------|-------------|
| `JOB_CONFIG_DIR` | `$XDG_CONFIG_HOME/job` | Config file directory |
| `JOB_STATE_DIR` | `$XDG_DATA_HOME/job` | Database and log directory |

## Acknowledgements

Inspired by [wwade/jobrunner](https://github.com/wwade/jobrunner).
