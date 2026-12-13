# Usage

## Commands

```bash
freeflight login            # Continue with ChatGPT: requests count toward your ChatGPT plan (Plus or Pro)
freeflight login anthropic  # or save an API key instead (also: login openai); it is asked for, never an argument
freeflight status           # which credentials are there
cd your/project
freeflight                  # interactive session in this directory
freeflight -c               # continue the last session here (--resume to pick one)
freeflight -p "fix the failing test"   # headless: activity on stderr, the final summary on stdout
freeflight -p "..." --json  # headless with one JSON event per line on stdout
freeflight -c -p "and now the tests"   # headless: the next message of the last session here (--resume ID for another)
git diff | freeflight -p -  # headless: the task is read from standard input
freeflight check            # a few small live requests that confirm the sign-in works end to end
freeflight --provider anthropic        # Claude through the Anthropic API (ANTHROPIC_API_KEY)
freeflight --provider openai-chat --api-base https://openrouter.ai/api/v1 --model <id> --api-key-env OPENROUTER_API_KEY
freeflight models           # the models you can use (--provider for another provider's, --sync to refresh catalog)
freeflight skills           # the skills a session here is told about
freeflight mcp              # MCP servers: list, add (--persistent for long-lived stdio), remove (see below)
freeflight sessions         # list (--all), `sessions export <id> [-o page.html]`, `sessions rm <id>`
freeflight stats            # token use of Freeflight sessions over the last 7 days (--by-model)
freeflight doctor           # offline environment and security self-check (no API calls)
freeflight gc               # reclaim disk space under ~/.freeflight (--days 30, --dry-run)
freeflight update           # where this binary runs from (rebuild it from the checkout to update)
```

Without a ChatGPT sign-in, the OpenAI API key is used: `OPENAI_API_KEY`, or the one saved with
`freeflight login openai`. With nothing to sign in with, an interactive session opens on the choices (continue with
ChatGPT, paste an OpenAI or an Anthropic API key, or how to set up a gateway or a local server) and sends nothing
until one is there; a pasted key is typed unseen and kept in `~/.freeflight/auth.json` only. `/login` brings the same
list back at any time.

## Providers

| Provider | Flag | Credentials |
|---|---|---|
| OpenAI Responses (default) | none | `freeflight login` (ChatGPT plan), `freeflight login openai` or `OPENAI_API_KEY` |
| Anthropic Messages | `--provider anthropic` | `freeflight login anthropic` or `ANTHROPIC_API_KEY` |
| OpenAI-compatible Chat Completions | `--provider openai-chat --api-base <url> --api-key-env <VAR>` | the variable you name, or `freeflight login --key-env <VAR>` |

Claude subscriptions cannot be used; Claude models need an API key.

Choose a frontier model, such as GPT-6-astra, Claude Opus 5.5 or Gemini 4 Carbon. Freeflight leaves the decisions to the
model; with lower-tier models (GPT-6 Sol, Claude Sonnet 5.5, DeepSeek V4.1 Flash) the paper found each model's
first-party harness scoring higher.

`"provider": "anthropic"` in `~/.freeflight/config.json` makes a provider the default, and so does
`freeflight login anthropic --default`. The first credential you add decides it by itself. A saved key is kept in
`~/.freeflight/auth.json`, which only your account can read; a key in the environment is passed on to commands.
Every setting is in [config.md](config.md).

## In a session

The interface takes the whole terminal, as Claude Code's fullscreen mode does: the input stays fixed at the bottom
and the conversation scrolls on its own above it (the wheel, PgUp/PgDn, Shift-↑/↓; Esc goes back to the newest).
Drag over the conversation to select: the selection is copied when you let go. When the session ends the
conversation is printed to the terminal's scrollback. With `"screen": "inline"` in config.json the interface draws in
the scrollback instead, and the terminal scrolls and selects. It holds your messages, the model's replies as rendered Markdown, a run of commands as one line
("Read 2 files, ran 3 shell commands"), and a line whenever the model edits its own context. A command that failed
stays under that line with how it ended and the end of its output; Ctrl-O shows every command with all of its output.
While the model works, a line above the input names the command that is running and for how long. Below sit the
input and a footer with the model, context use and cost.

| Key | What it does |
|---|---|
| Enter | send; while the model works, the message is delivered at its next step |
| ↑, ↓ | go through what you sent; past the newest, back to what you were typing |
| ↑ on an empty input, while the model works | take back the last queued message before the model reads it |
| Ctrl-R | search what you sent (also while the model works); the pick goes in the input |
| Ctrl-F | find words in the conversation: Enter or `n` older, `N` newer, Esc closes |
| Alt-↑, Alt-↓ (Ctrl-↑, Ctrl-↓) | go to your previous or next message in the conversation |
| Alt-P | switch model |
| Ctrl-L | draw the screen again |
| Wheel, PgUp, PgDn, Shift-↑/↓ | scroll the conversation; Esc goes back to the newest |
| Drag | select in the conversation; the selection is copied when you let go |
| Alt+Enter, Ctrl-J | new line (Shift+Enter too, in terminals that tell it apart) |
| Ctrl-G, Ctrl-X Ctrl-E | write the message in `$VISUAL` or `$EDITOR`; what is saved comes back to send |
| Ctrl-Z | suspend to the shell; `fg` brings it back |
| Esc, Ctrl-C | stop the turn (the model call and the running command); the model keeps what it had written |
| Esc Esc | clear the input (↑ brings it back), or rewind to before one of your messages |
| Ctrl-V | paste an image (or drag an image file in) |
| Ctrl-O | show the commands' output in full (a running one as it comes), and fold it again |
| Ctrl-D | quit; the conversation stays in the terminal's scrollback (while the model works, a second Ctrl-D) |
| `?` | list the shortcuts |

Type `/` for commands and `@` for files (the model reads a file itself if it wants to). A long paste is shown
collapsed. Start a line with `!` to run a command yourself and share its output with the model; `!!` runs it without
sharing.

| Command | What it does |
|---|---|
| `/model`, `/effort`, `/thinking`, `/theme`, `/resume` | arrow-key pickers; `/model` searches every connected provider's models by provider and model name |
| `/theme auto` | follow terminal appearance where supported; run again to recheck the background |
| `/resume` (or `/sessions`) | this folder's conversations; `/resume all` every folder's, `/resume WORDS` filtered; the banner says how many there are |
| `/init`, `/review` | ask the model to write an AGENTS.md for this repository, or to review the uncommitted changes |
| `/context` | open the model's editable transcript in `$EDITOR` |
| `/skills` | the skills this folder's sessions are told about |
| `/diff` | what the files changed since your last message (`/diff all`: the whole session; `/diff PATH` for one) |
| `/undo` | restore the files to before one of your messages, one turn at a time |
| `/copy` | copy the model's last reply as Markdown; `/copy N` the Nth from the end, `/copy code` a code block |
| `/fork` (or `/branch`) | go on in a copy of this session; it stays as it was (`--resume ID --fork` from the shell) |
| `/vim` | vim keys in the input, or the usual ones again (`editor_mode` in config) |
| `/export` | save the session as a self-contained web page |
| `/status` | model, credentials, context, token use, MCP servers and skills |
| `/usage` | OpenCode Go: the 5-hour, weekly and monthly allowance and, with a sign-in, spend against the workspace's budgets; ChatGPT: the usage page |
| `/new` (or `/clear`), `/rename` | start a fresh session (in the same folder, as trusted as this one), name this one |
| `/mcp` | your MCP servers; pick one to list its tools (`/mcp NAME`) |
| `/connect`, `/login` | connect ChatGPT, sign in to your OpenCode account, or paste an OpenCode Go key (typed unseen) |
| `/logout` | disconnect a provider |
| `/help`, `/quit` (or `/exit`) | commands by group and the keys; leave |

With `auto`, supported terminals notify Freeflight when their appearance changes. Other terminals are detected at
startup; run `/theme auto` again to request a fresh background reading. Explicit `light` and `dark` selections stay
fixed. If the terminal does not answer a fresh query, the current palette stays in use.

A word after `/` that is no command is not sent to the model: Freeflight says so and offers the closest one.

A turn longer than 30 seconds rings the terminal bell when it ends; set `"notify": "system"` (macOS notification) or
`"off"` in `~/.freeflight/config.json`.

## What the model is given

The first message of a session carries the environment (cwd, OS, shell, date, git root), your own
`~/.freeflight/AGENTS.md` if you keep one, every `AGENTS.md` from the repository root down to the current directory
(`CLAUDE.md` where a directory has no `AGENTS.md`), and one line per skill. The system prompt is
[`src/freeflight/prompt.md`](../src/freeflight/prompt.md): seven lines.

## Skills

A skill is a directory with a `SKILL.md` that opens with its name and description (the
[Agent Skills](https://agentskills.io) format):

```markdown
---
name: release
description: Cut a release: bump the version, tag, build, publish.
---
1. ...
```

Freeflight looks in `~/.freeflight/skills/`, and in a folder you trust also in `.agents/skills/` and
`.freeflight/skills/` of the repository and of the current directory. The model is told each skill's name,
description and path, and reads the file itself when a task matches; nothing of a skill is in the context until
then. `freeflight skills` (or `/skills`) lists what a session is told about. Without skills the first message is what
it was. `/NAME` (a skill's name) asks the model to use that skill.

### Your own commands

A Markdown file in `~/.freeflight/commands/` (and, in a folder you trust, in `.freeflight/commands/` of the repository)
is a command named after it, in the terminal and the browser: `/fix-issue 42` sends the text of `fix-issue.md`,
with `42` put in at `$ARGUMENTS` (or after the text). A `description:` between `---` lines at the top is shown in
the `/` menu. It sends a message as you would type it; Freeflight's own commands keep their names.

## MCP servers

Freeflight gives the model one tool, bash, and MCP does not change that: a server is reached with a command.

```bash
freeflight mcp add files -- npx -y @modelcontextprotocol/server-filesystem ~/notes   # a server started as a process
freeflight mcp add docs --url https://example.com/mcp --header 'Authorization=Bearer ${DOCS_TOKEN}'   # one over HTTP
freeflight mcp                      # list them; `freeflight mcp remove NAME` removes one
freeflight mcp tools files          # a server's tools, one line each
freeflight mcp tools files read_file   # one tool with its description and input schema
freeflight mcp call files read_file '{"path": "todo.md"}'
```

Servers are kept under `mcp_servers` in `~/.freeflight/config.json`. `${NAME}` in `--env` and `--header` values is
read from the environment at each call, so a token does not have to be in the file.

A session whose first message is sent while servers are set up is told their names and the `tools` and `call`
commands, nothing more. The model lists a server's tools when it wants them, so no tool description is in the
context before that, and a session without servers starts as it always did.

A server is started (or connected to) for each call, with your permissions, like any other command. Tools are all
this client asks a server for; a server's own requests (sampling, roots, elicitation) are declined. A repository cannot add servers.

## Headless runs

`freeflight -p TASK` works on one task and prints the model's summary on stdout; what it does on the way goes to
stderr. The exit status is 0 when the run ended normally, 1 on an error or a reached usage limit, 2 when it could
not start (no credentials, no task) and 130 when interrupted.

- `-p -` reads the task from standard input. Standard input is read only when asked for like this.
- `-c -p TASK` sends TASK as the next message of the most recent session in this directory, and
  `--resume ID -p TASK` of a given one. The session keeps its provider; `--model` and `--effort` apply to this run.
- Nobody is asked whether to trust the folder, so a folder you have not trusted runs without its `AGENTS.md` and
  project skills, and stderr says so when it has them.
- A task or message that is a slash command of the kind that is a message (your own, a trusted project's, a
  skill, `/init`, `/review`) is sent as the text it stands for, as in the terminal. Freeflight's own commands
  (`/model`, `/undo`, ...) are interactive only.

With `--json`, stdout carries one JSON object per line instead:

| `type` | Fields | When |
|---|---|---|
| `session` | `schema`, `id`, `path`, `version`, `resumed` | first |
| `model_call` | `turn` | before each request to the model |
| `text`, `reasoning` | `delta` | as the reply or a reasoning summary streams |
| `tool_start` | `name`, `args` | before a tool runs |
| `tool_end` | `name`, `result` | after it |
| `context_edit` | counts before and after, `when` | the model (or you) edited the transcript |
| `compaction_start`, `compaction`, `compaction_failed` | token estimates, archive path or error | optional auto-compaction |
| `retry` | `reason`, `status`, `wait_s`, `attempt` | a failed model call is tried again (its streamed text is sent again) |
| `result` | `status`, `summary`, `session`, `model`, `usage` | last |

`schema` is 1. It goes up when an event changes its meaning or loses a field; new events and new fields do not
change it, so ignore what you do not know.

## Trust and permissions

Freeflight has no sandbox and does not ask before a command runs. Every command the model runs, and every MCP server it
calls, does whatever your account can do: read and write any of your files, use the network, push with your git
credentials. That is by design: you draw the boundary around Freeflight, not inside it. For a repository or a task
you do not trust, run Freeflight in a container or a VM ([container.md](container.md) has a ready setup).

The first interactive start in a folder asks whether you trust it; the answer is kept per repository under `projects`
in `~/.freeflight/config.json`. Trust decides one thing: whether the folder's `AGENTS.md` (or `CLAUDE.md`) and its
project skills (`.agents/skills/`, `.freeflight/skills/`) go into the first message of a session. A folder you have
not trusted cannot add instructions to the model that way. It does not limit what commands can do.

What still keeps a mistake small:

- **Undo.** `/undo` and rewinding restore the working directory's files from per-turn snapshots (below). They do not
  undo anything outside it, anything a command sent over the network, or a `git push`.
- **Environment.** `shell_environment_policy` in `config.json` keeps variables out of commands, for example
  `{"ignore_default_excludes": false}` to leave out every `*KEY*`, `*SECRET*` and `*TOKEN*` variable
  ([config.md](config.md)).
- **Hooks.** A `pre_bash` hook in `config.json` sees every command first and can refuse it, which is where a policy
  of your own goes (for example, no `git push`).

See the [security model](security.md).

## Undo

Before each of your messages the files are snapshotted into a private repository for the folder, shared by its
sessions, in `~/.freeflight/snapshots/` (in a git repository it reads the project's own objects instead of copying
them, and never writes to your repository, index or branches); `/undo` restores them, one turn at a time. Files your `.gitignore` excludes are not
snapshotted, nor are files over 1 MB (data, media, archives) or folders that can be made again (`node_modules`,
`.venv`, `venv`, `__pycache__`, tool caches); a file left out once stays out for the session. The snapshot is taken
while the model is first called, so it does not hold the model up; the model's first command waits for it. Undo
is off when the working directory is your home directory.

## Files

| Path | Contents |
|---|---|
| `~/.freeflight/auth.json` | credentials (mode 0600): the ChatGPT sign-in and saved API keys |
| `~/.freeflight/config.json` | your settings: every key is in [config.md](config.md) |
| `~/.freeflight/AGENTS.md` | your own instructions for every session |
| `~/.freeflight/skills/` | your skills |
| `~/.freeflight/sessions/` | one directory per session: transcript, journal, call trace, its list of snapshots |
| `~/.freeflight/snapshots/` | one repository per folder worked in, holding the snapshots of all its sessions |
| `~/.freeflight/models.json` | cached model list and context windows |

## Prices

The cost shown to you and to the model comes from a built-in table of list prices
(`PRICING` in [`runtime/agent.py`](../src/freeflight/runtime/agent.py), with the date each block was read). Providers
change prices; when the table is out of date, set `pricing_per_token` in a session's `config.json`. A model the table
does not know shows no cost rather than a wrong one. With a ChatGPT sign-in the figure is what the tokens would cost
at API prices, not what you are charged.

## Steering a running response

A message you send while the model works normally waits for its next step: after the command it is running, before
it is called again. With the GPT-6 family at OpenAI (a ChatGPT sign-in or an OpenAI API key), the interactive
session and the browser instead use the Responses API's WebSocket mode and send the message into the response the
model is writing (`response.steer`). The service lets the model finish the item it is on (a paragraph of its reply,
a thought, a tool call) and continues in a new response that has your message, so the model changes course without
first finishing what it was doing. A response that ends in a command is not continued by the service; your message
then goes with the command's output, as before. `"mid_turn_steering": false` in `config.json` turns this off,
`true` turns it on for a gateway that supports it; headless runs never use it.

### Optional fixed-threshold context compaction

By default, the model decides what to keep by editing its own transcript. To enable automatic rolling summaries,
set `compaction` in config.json. Turning it off restores model-managed behavior for future requests; existing summaries remain. While it is off, a last-resort fallback still summarizes once
if the context would no longer fit the model's window. See [configuration](config.md#optional-context-compaction) for
JSON settings, per-model overrides, archives, token estimates and the information that summaries may lose.
