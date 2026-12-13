# Rules for coding agents in this repository

Freeflight itself loads this file into the first message of a session started here. Other agents that read `AGENTS.md`
do the same.

## Commands

```bash
go build -o freeflight ./cmd/freeflight            # build
gofmt -l cmd internal                               # format check; must print nothing
go vet ./...                                        # lint; must print nothing
go test ./internal/agent/ -run <Name>               # targeted test (fast: run this while iterating)
go test -race ./...                                 # everything, as CI runs it
```

While iterating locally, run `go vet` and only the directly affected package's tests; leave the cross-OS run to
GitHub CI.

## Layout

- `cmd/freeflight/`: the entry point.
- `internal/agent/`: the agent loop, the three provider APIs (Responses, Chat Completions, Anthropic Messages) and the
  conversions between them, retries, compaction, the call trace, `meta.json`.
- `internal/auth/`, `internal/opencode/`: the ChatGPT sign-in, the OpenCode account sign-in or Go key,
  its usage and spend, and its models.
- `internal/session/`: session directories, settings, the two providers' models and the search, the first message's
  context block, skills, user commands, hooks, exports.
- `internal/snapshots/`: the per-turn snapshots of the working directory behind `/undo` and `/diff`.
- `internal/mcp/`: the MCP client behind `freeflight mcp`. Servers are reached from bash; they are never turned into
  tools of the model.
- `internal/ui/`: what the agent does as terminal lines (the thread, Markdown via Glamour, status texts), shared by
  `-p` and the interface.
- `internal/tui/`: the interactive interface (Bubble Tea, inline: finished blocks go to the scrollback).
- `internal/cli/`: the command line and its subcommands.
- `internal/assets/prompt.md`: the system prompt (embedded in the binary).
- Tests sit beside the code (`*_test.go`). They script the model APIs with `httptest` servers.

## Rules

- What the model sees (`internal/assets/prompt.md`, the tool descriptions in `agent.ToolSpecs`, the status line,
  harness notes, the first message's context block in `session.ContextBlock`) is not changed as part of another task.
  Ask first.
- Do not add a feature that decides something for the model: no plan mode, todo tool, sub-agent tool, automatic
  compaction or approval prompt.
- A change in behaviour comes with a test. Never call a real model API from a test.
- The version lives in `internal/version/version.go`.
- Lines are at most 120 characters. Comments say why, not what.
- Never write credentials, tokens or the contents of `~/.freeflight/auth.json` to a log, transcript or test fixture.
- Do not commit temporary debugging or reproduction artifacts (such as local `reproductions/` scripts or screenshots).
- After implementing a feature and verifying that its tests pass, commit your changes for that feature.
- Commit only your own changes; leave unrelated or pre-existing changes untouched unless explicitly asked to
  include them.
- Do not push or tag unless asked.
