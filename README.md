# Freeflight

A coding agent for the terminal that leaves the decisions to the model: one `bash` tool and control over its own
context.

Freeflight is a fork of [Microsoft FreeHand](https://github.com/microsoft/FreeHand) (MIT, see [LICENSE](LICENSE)).
It is not affiliated with or endorsed by Microsoft.

## Run

```bash
uv run freeflight login             # your ChatGPT plan
uv run freeflight login opencode    # or paste an OpenCode Go key
uv run freeflight
```

## Models and providers

`/connect` adds a provider inside a session. `/model` lists the models of every connected provider and searches them
by provider and model name (`go glm`, `chatgpt sol`). Switching keeps the conversation.

## Security

There is no sandbox: commands run with your permissions. Use a container or a virtual machine for code you do not
trust. See [docs/security.md](docs/security.md).

## Documentation

[Usage](docs/usage.md) · [Configuration](docs/config.md) · [Containers](docs/container.md) · [ACP](docs/acp.md)

## Development

```bash
uv sync --extra dev
uv run pytest -q
```
