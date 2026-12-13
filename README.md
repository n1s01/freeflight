# Freeflight

A coding agent for the terminal that leaves the decisions to the model: one `bash` tool and control over its own
context.

Freeflight is a fork of [Microsoft FreeHand](https://github.com/microsoft/FreeHand) (MIT, see [LICENSE](LICENSE)).
It is not affiliated with or endorsed by Microsoft.

## Build and run

Freeflight is one Go binary (Go 1.24 or newer). Its interface is drawn with
[Bubble Tea](https://github.com/charmbracelet/bubbletea) in inline mode: what is finished goes to your terminal's
own scrollback, and only the live part (the reply being written, the running command, the input) is redrawn.

```bash
go build -o freeflight ./cmd/freeflight
./freeflight login             # your ChatGPT plan
./freeflight login opencode    # or sign in to OpenCode (--key: paste an OpenCode Go key)
./freeflight
```

## Models and providers

`/connect` adds a provider inside a session. `/model` lists the models of every connected provider and searches them
by provider and model name (`go glm`, `chatgpt sol`). Switching keeps the conversation.

## Security

There is no sandbox: commands run with your permissions. Use a container or a virtual machine for code you do not
trust. See [docs/security.md](docs/security.md).

## Documentation

[Usage](docs/usage.md) · [Configuration](docs/config.md) · [Containers](docs/container.md)

## Development

```bash
go vet ./...
go test ./...
```
