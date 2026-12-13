# Running Freeflight in a container

Freeflight has no sandbox: the model's commands run with your permissions (see the
[security model](security.md)). When you work on a repository you do not trust, or want a task to
run unattended, put the boundary around Freeflight itself. A container that sees only your project and a home of its
own is the simplest way.

What this gives you: commands can change the project folder you mount and nothing else on your machine. They cannot
read your home directory, SSH keys, cloud credentials or other repositories. What it does not: the container still
reaches the network (it has to, to reach the model), so anything in the mounted folder can be sent out, and whatever
the model writes into the folder is there when you open it on your machine (review it, including `.git/hooks` and
`.git/config`, before running it outside).

## The image

Save this as `Dockerfile` in an empty folder:

```dockerfile
# Built from this repository: run `docker build` at its root.
FROM golang:1.24 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /freeflight ./cmd/freeflight

FROM debian:stable-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends bash git curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /freeflight /usr/local/bin/freeflight

# Freeflight's own home (sign-in, sessions, settings) lives in a volume, not in your home directory.
ENV FREEFLIGHT_HOME=/freeflight-home
RUN mkdir -p /freeflight-home /work && chmod 777 /freeflight-home /work
WORKDIR /work
ENTRYPOINT ["freeflight"]
```

Add what your projects need to build and test (`nodejs`, `build-essential`, ...) to the `apt-get install` line, so
the model does not have to install it on every run.

```bash
docker build -t freeflight .
```

## Signing in

**With an API key** (the simplest): pass it from your environment.

```bash
docker run --rm -it -v "$PWD":/work -v freeflight-home:/freeflight-home -e OPENAI_API_KEY freeflight
```

Use `-e ANTHROPIC_API_KEY` and `--provider anthropic` for Claude, or the variable your gateway uses.

**With ChatGPT:** the sign-in returns to a port on 127.0.0.1, which the browser on your machine cannot reach inside a
container. Sign in on your machine into a Freeflight home kept only for the container, and mount that:

```bash
FREEFLIGHT_HOME=~/.freeflight-container freeflight login
docker run --rm -it -v "$PWD":/work -v ~/.freeflight-container:/freeflight-home freeflight
```

Keep that folder for the container only: do not point an ordinary `freeflight` session on your machine at it, since
the container can write to its settings (hooks among them).

## Using it

Everything after the image name goes to `freeflight`:

```bash
docker run --rm -it -v "$PWD":/work -v freeflight-home:/freeflight-home -e OPENAI_API_KEY freeflight          # a session
docker run --rm -it -v "$PWD":/work -v freeflight-home:/freeflight-home -e OPENAI_API_KEY freeflight -c       # continue it
docker run --rm -v "$PWD":/work -v freeflight-home:/freeflight-home -e OPENAI_API_KEY freeflight -p "fix the failing test"
```

The sessions, the folder's trust answer and `/undo` snapshots stay in the `freeflight-home` volume between runs.

- **File ownership (Linux).** The container runs as root, so files it creates in the project belong to root. Add
  `--user "$(id -u):$(id -g)" -e HOME=/tmp` to run as you, and use it on every run with that volume: a volume first
  used as root keeps its sessions root's, and a later run as you cannot write there (`docker volume rm
  freeflight-home` starts it again).
- **The project looks empty inside (macOS).** Colima and some other runtimes share only your home directory with
  their VM by default, so a project elsewhere (under `/tmp`, another disk) is mounted as an empty folder. Keep the
  project under your home directory, or add the path to the runtime's mounts.
- **Committing and pushing.** The container has no SSH keys or git credentials, so the model can commit but not
  push. Push from your machine after reading what it did.
- **Do not mount** your home directory, `~/.ssh`, `/var/run/docker.sock` or an SSH agent socket into the container:
  each of them hands back what the container takes away.
