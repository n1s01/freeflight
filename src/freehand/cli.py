"""Command line entry point: the interactive session, headless runs and the subcommands."""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from collections import Counter
from pathlib import Path
from typing import Any

from freehand import __version__
from freehand.runtime import agent as runtime
from freehand import services
from freehand.runtime import auth, opencode, providers

PROMPT = Path(__file__).resolve().parent / "prompt.md"
DIST = "freehand-ai"                 # the distribution name; the command and the package are called freehand
SOURCE = "git+https://github.com/microsoft/FreeHand"     # where install.sh builds it from; not on PyPI yet
CHECK_MODEL = "gpt-6.1-sol"          # live checks use this model by default, not the benchmark model (gpt-6-astra)
UNTRUSTED_HEADLESS = ("This folder is not trusted, so its AGENTS.md and project skills are left out. To load them, "
                      "run `freehand` here once and trust the folder.")
CHECK_TASK = ("This is a connectivity check of the Freehand harness. Call the bash tool with command "
              "'echo freehand-check && cat check_token.txt' right now, then reply with its output.")


def reasoning_round_trip(token: str, model: str, api_base: str) -> tuple[bool, str]:
    """Two direct calls: one that needs some reasoning, then one that sends its encrypted reasoning back."""
    import urllib.request

    def call(items: list[dict[str, Any]]) -> dict[str, Any]:
        body = {"model": model, "instructions": "You are a careful assistant.", "store": False, "stream": True,
                "reasoning": {"effort": "high"}, "include": ["reasoning.encrypted_content"], "input": items}
        req = urllib.request.Request(f"{api_base.rstrip('/')}/responses", data=json.dumps(body).encode(), method="POST",
                                     headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}",
                                              "User-Agent": runtime.Agent.user_agent})
        with urllib.request.urlopen(req, timeout=300) as resp:
            return runtime.read_stream(resp)

    def user(text: str) -> dict[str, Any]:
        return {"type": "message", "role": "user", "content": [{"type": "input_text", "text": text}]}

    items = [user("A train leaves at 09:47 and arrives at 14:12; a second leg takes 2h55m after a 38-minute wait. "
                  "At what time does the trip end? Answer with the time only.")]
    first = call(items)
    kept = [{k: it[k] for k in ("type", "id", "summary", "encrypted_content") if k in it}
            for it in first.get("output", []) if it.get("type") == "reasoning" and it.get("encrypted_content")]
    if not kept:
        return False, "no encrypted reasoning item was returned"
    answer = [{"type": "message", "role": "assistant", "content": it.get("content", [])}
              for it in first["output"] if it.get("type") == "message"]
    second = call(items + kept + answer + [user("Add 1 hour 5 minutes to that. Time only.")])
    return second.get("status") == "completed", f"{len(kept)} item(s) returned and accepted on the next request"


def plan_line() -> str:
    return f"Using ChatGPT plan · Manage usage: {auth.USAGE_URL}"


def remote_sign_in(port: int = auth.DEFAULT_PORT) -> str | None:
    """On a machine reached over SSH, or in a container, the browser that signs in is on another computer, and the
    sign-in ends at 127.0.0.1 on this one, which that browser cannot reach. What to do about it, or None here."""
    if os.environ.get("SSH_CONNECTION") or os.environ.get("SSH_TTY"):
        return (f"This is a remote machine: the sign-in ends at 127.0.0.1:{port} here. Forward that port from "
                f"your own computer first (ssh -L {port}:127.0.0.1:{port} <this host>), then open the link there.")
    if Path("/.dockerenv").exists() or Path("/run/.containerenv").exists():
        return (f"This is a container: the sign-in ends at 127.0.0.1:{port} inside it, which your browser cannot "
                "reach. Sign in on your own machine instead (see docs/container.md), or publish the port.")
    return None


def login_opencode(args: argparse.Namespace) -> int:
    """Save the OpenCode Go key, after the service accepts it. It is read without echo, or from a pipe."""
    import getpass
    key = (getpass.getpass("OpenCode Go key (not shown): ") if sys.stdin.isatty() else sys.stdin.readline()).strip()
    if not key:
        print("No key given; nothing was saved.", file=sys.stderr)
        return 1
    try:
        problem = opencode.check_key(key)
    except OSError as exc:
        print(f"Could not reach OpenCode Go to check the key ({exc}); saving it unchecked.", file=sys.stderr)
        problem = None
    if problem:
        print(f"{problem} Nothing was saved.", file=sys.stderr)
        return 1
    auth.Store().set_api_key(opencode.KEY_ENV, key)
    print(f"OpenCode Go key saved in {auth.Store().path}.")
    return 0


def connected_now(service: str, default: bool) -> None:
    """After a sign-in: new sessions use it when asked to, or when it is the only provider there is."""
    from freehand import session
    if default or services.connected() == [service]:
        session.set_default(service)
        print(f"New sessions use {services.NAMES[service]}.")


def cmd_login(args: argparse.Namespace) -> int:
    if args.service == services.OPENCODE:
        rc = login_opencode(args)
        if rc == 0:
            connected_now(services.OPENCODE, args.default)
        return rc
    store = auth.Store()
    hint = remote_sign_in(args.port)
    if hint:
        print(hint, file=sys.stderr)
    try:
        acct, first = auth.login(store, new_account=args.new_account, port=args.port,
                                 open_browser=(lambda url: None) if args.no_browser or hint else None)
    except auth.AuthError as exc:
        print(f"Sign-in failed: {exc}", file=sys.stderr)
        return 1
    print(f"Signed in with ChatGPT as {acct.get('email') or acct['subject']}.")
    if not acct.get("plan_usage"):
        print("Plan usage was not granted, so Freehand cannot use your ChatGPT plan with this sign-in. Run "
              "`freehand login` again and allow it.")
        return 1
    if first:
        print("\nYou're using your ChatGPT plan\n"
              "Freehand's requests count toward your ChatGPT plan usage. You can cap Freehand's weekly share or check "
              f"your usage at {auth.USAGE_URL}\n")
    print(plan_line())
    connected_now(services.CHATGPT, args.default)
    return 0


def cmd_logout(args: argparse.Namespace) -> int:
    store = auth.Store()
    if args.service == services.OPENCODE:
        print("Removed the saved OpenCode Go key." if store.set_api_key(opencode.KEY_ENV, None)
              else "No saved OpenCode Go key.")
        return 0
    if not store.has_login():
        print("Not signed in with ChatGPT.")
        return 0
    revoked = auth.logout(store)
    print("Signed out of ChatGPT." if revoked else "Signed out of ChatGPT here; revocation was not confirmed.")
    return 0


def cmd_status(args: argparse.Namespace) -> int:
    """The connected providers, without showing any secret."""
    import os

    from freehand import session
    store = auth.Store()
    acct = store.active()
    if acct and acct.get("refresh_token"):
        print(f"Signed in with ChatGPT as {acct.get('email') or acct['subject']}")
        if acct.get("plan_usage"):
            print(plan_line())
        else:
            print("Plan usage is not enabled for this sign-in; run `freehand login` again and allow it.")
    else:
        print("ChatGPT: not connected (`freehand login`).")
    if providers.api_key(opencode.KEY_ENV):
        print(f"OpenCode Go: key {'in the environment' if os.environ.get(opencode.KEY_ENV) else 'saved'}")
    else:
        print("OpenCode Go: not connected (`freehand login opencode`).")
    settings = session.load_settings()
    have = services.connected()
    default = settings.get("service") or (have[0] if have else services.CHATGPT)
    print(f"Provider of new sessions: {services.NAMES.get(default, default)}")
    print(f"Credentials: {store.path}")
    return 0 if have else 1


def cmd_models(args: argparse.Namespace) -> int:
    """The models of the connected providers (or of --provider), optionally searched by provider and model name."""
    from freehand import session
    if args.sync:
        try:
            count = session.sync_catalog(url=args.catalog_url or None)
        except Exception as exc:  # noqa: BLE001
            print(f"Could not sync model catalog: {exc}", file=sys.stderr)
            return 1
        print(f"Synced {count} model entries into {auth.home() / 'models.json'}." if count else
              "Catalog sync is disabled (`model_catalog_url` is empty/null) or returned no entries.")
        return 0
    wanted = [args.provider] if args.provider else services.connected()
    if not wanted:
        print("No provider is connected: `freehand login` or `freehand login opencode`.", file=sys.stderr)
        return 1
    listed: list[services.Model] = []
    failed = False
    for service in wanted:
        try:
            listed += services.models(service, fresh=True)
        except (OSError, ValueError, auth.AuthError) as exc:
            print(f"{services.NAMES[service]}: {exc}", file=sys.stderr)
            failed = True
    group = None
    for index in services.search(args.query or "", listed):
        model = listed[index]
        if model.service != group:
            group = model.service
            print(f"{services.NAMES[group]} (--provider {group})")
        print(f"  {model.id:36} {model.name}")
    return 1 if failed else 0


def _tool_outputs(items: list[dict[str, Any]], prov_name: str) -> list[str]:
    if prov_name == providers.RESPONSES:
        return [str(i.get("output") or "") for i in items if i.get("type") == "function_call_output"]
    if prov_name == providers.ANTHROPIC:
        return [str(b.get("content") or "") for i in items
                if i.get("role") == "user" and isinstance(i.get("content"), list)
                for b in i["content"] if isinstance(b, dict) and b.get("type") == "tool_result"]
    return [str(i.get("content") or "") for i in items if i.get("role") == "tool"]


def cmd_check(args: argparse.Namespace) -> int:
    """Live check of a provider or the ChatGPT sign-in: model list, then a tiny agent run that streams, calls bash,
    carries reasoning and harness status messages across requests, and finishes."""
    from freehand import session as sess
    ok = True

    def report(passed: bool, text: str) -> None:
        nonlocal ok
        ok = ok and passed
        print(f"  {'✓' if passed else '✗'} {text}")

    service = getattr(args, "service", None) or getattr(args, "provider", None) or ""
    model_arg = getattr(args, "model", None) or getattr(args, "session_model", None)
    overrides = {k: v for k, v in (("service", service), ("model", model_arg)) if v}
    cfg = sess.new_config(Path.cwd(), interactive=False, overrides=overrides)
    store = auth.Store()
    acct = store.active()
    use_chatgpt = services.of(cfg) == services.CHATGPT and bool(acct and acct.get("refresh_token"))
    if use_chatgpt:
        assert acct is not None
        print(f"Freehand {__version__} check: Sign in with ChatGPT as {acct.get('email') or acct['subject']}")
        print(f"  {plan_line()}")
        print("  This sends a few small requests on your ChatGPT plan.")
        try:
            token = store.access_token()
            models = auth.list_models(token, runtime.DEFAULT_CONFIG["api_base"])
        except Exception as exc:  # noqa: BLE001
            report(False, f"listing models failed: {exc}")
            return 1
        slugs = [m["slug"] for m in models]
        report(bool(slugs), f"{len(slugs)} models available: {', '.join(slugs[:12]) or 'none'}")
        model = model_arg or (CHECK_MODEL if CHECK_MODEL in slugs else (slugs[0] if slugs else None))
        if not model:
            return 1
        run_cfg: dict[str, Any] = {"model": model, "reasoning_effort": args.effort, "auth": "chatgpt", "max_turns": 6}
    else:
        problem = sess.credentials_problem(cfg)
        if problem:
            print(problem, file=sys.stderr)
            return 1
        print(f"Freehand {__version__} check: {cfg.get('provider')} at {cfg.get('api_base')}")
        model = str(cfg.get("model") or "")
        if services.of(cfg) == services.OPENCODE:
            listed = opencode.models(fresh=True)
            report(model in listed, f"{len(listed)} models listed; {model} "
                   + ("is one of them" if model in listed else "is not one of them"))
        run_cfg = {**cfg, "model": model, "reasoning_effort": args.effort, "max_turns": 6}

    print(f"  model for the run: {model} (reasoning effort {args.effort})")
    events: Counter[str] = Counter()
    with tempfile.TemporaryDirectory(prefix="freehand-check-") as td:
        sdir, work = Path(td) / "session", Path(td) / "work"
        sdir.mkdir()
        work.mkdir()
        (work / "check_token.txt").write_text("ok\n", encoding="utf-8")
        shutil.copyfile(PROMPT, sdir / "prompt.md")
        (sdir / "task.md").write_text(sess.context_block(work, project=False) + CHECK_TASK + "\n", encoding="utf-8")
        (sdir / "config.json").write_text(json.dumps({**run_cfg, "workdir": str(work)}), encoding="utf-8")
        agent = runtime.Agent(sdir)
        agent.log_to_stderr = False
        agent.stream_listener = lambda kind, data: events.update([kind])
        rc = agent.run()
        meta = json.loads((sdir / ".state" / "meta.json").read_text(encoding="utf-8"))
        items = json.loads((sdir / "transcript.json").read_text(encoding="utf-8"))["items"]

    done = meta["status"] == "done"
    report(done, f"agent run: status {meta['status']} after {meta['model_calls']} model calls"
           + ("" if done else f" — {str(meta.get('finish_summary'))[:600]}"))
    report(events["response.completed"] >= 1 and events["response.output_item.done"] >= 1,
           f"streaming: {events['response.completed']} completed responses, {sum(events.values())} events")
    outputs = _tool_outputs(items, str(run_cfg.get("provider") or providers.RESPONSES))
    report(any("freehand-check" in o for o in outputs), "function tool call (bash) accepted and executed")
    if use_chatgpt:
        try:
            passed, detail = reasoning_round_trip(store.access_token(), model, runtime.DEFAULT_CONFIG["api_base"])
        except Exception as exc:  # noqa: BLE001
            passed, detail = False, f"failed: {exc}"
        report(passed, f"encrypted reasoning round trip: {detail}")
        developer = [i for i in items if i.get("role") == "developer"]
        report(bool(developer) and done and meta["model_calls"] >= 2,
               f"developer-role status messages accepted ({len(developer)} in the transcript)")
    else:
        report(done and meta["model_calls"] >= 2,
               f"multi-turn tool + status round trip accepted ({meta['model_calls']} model calls)")
    print(f"  tokens: input {meta['input_tokens']:,} (cached {meta['cached_tokens']:,}), output {meta['output_tokens']:,}")
    print("All checks passed." if ok and rc == 0 else "Some checks failed.")
    return 0 if ok and rc == 0 else 1


def ask_trust(cwd: Path) -> bool | None:
    """The first time in a folder: whether the person trusts what is in it. None when they backed out."""
    from freehand import session, style, tui
    palette = style.PALETTES[style.detect(session.load_settings().get("theme"))]
    rows = [("Yes, I trust this folder", "its AGENTS.md and project skills are loaded"),
            ("No", "its AGENTS.md and project skills are left out")]
    pick = tui.select("Do you trust the files in this folder?", rows, style=style.pt_style(palette), filterable=False,
                      subtitle=f"{session.project_key(cwd)}\n Either way, commands run with your permissions: Freehand "
                               "has no sandbox. Use a container for code you do not trust.")
    if pick is None:
        return None
    session.set_trust(cwd, pick == 0)
    return pick == 0


def run_print(task: str, cwd: Path, overrides: dict[str, Any], as_json: bool = False, *, cont: bool = False,
              resume: str | None = None) -> int:
    """Headless: one task, activity on stderr, the model's final reply on stdout. With *cont* or *resume* the
    task is the next message of an earlier session; `-` reads the task from standard input."""
    from rich.console import Console

    from freehand import session, ui, usercommands
    if task.strip() == "-":
        task = sys.stdin.read()
    if not task.strip():
        print("No task: give it after -p, or use `-p -` and write it to standard input.", file=sys.stderr)
        return 2
    d: Path | None = None
    if resume:
        d = session.find(resume)
        if d is None:
            print(f"No single session matches {resume!r} (see `freehand sessions --all`).", file=sys.stderr)
            return 2
    elif cont or resume is not None:
        found = session.for_cwd(cwd, interactive_only=False)
        if found:
            d = found[0]["path"]
        else:
            print("No earlier session in this directory; starting a new one.", file=sys.stderr)
    console = Console(stderr=True, highlight=False)
    json_out = sys.stdout if as_json else None
    if d is not None:
        bound = ["service"] if "service" in overrides else []
        if bound:                                    # a session keeps the API it was started with
            print("Ignored for a resumed session: --provider (/model moves it).", file=sys.stderr)
        rc, summary = ui.run_headless(d, console=console, json_out=json_out, message=task.strip(),
                                      overrides={k: v for k, v in overrides.items() if k not in bound})
    else:
        trusted = session.trust(cwd) is True
        if not trusted and (session.project_files(cwd) or session.skills(cwd) != session.skills(cwd, project=False)):
            # Nobody is asked here, so without this line the project's instructions would just quietly be missing.
            print(UNTRUSTED_HEADLESS, file=sys.stderr)
        d = session.create(cwd, interactive=False, overrides=overrides)
        agent = runtime.Agent(d)
        agent.load_config()
        problem = session.credentials_problem(agent.cfg)
        if problem:                                  # before any request: the service would only answer 401
            from freehand.runtime import calltrace
            shutil.rmtree(d, ignore_errors=True)
            shutil.rmtree(calltrace.trace_dir(d), ignore_errors=True)
            print(problem, file=sys.stderr)
            if as_json:                              # a script reading the events still gets its result line
                print(json.dumps({"type": "result", "status": "error", "summary": problem}), flush=True)
            return 2
        # a slash command that is a message (yours, a trusted project's, a skill, /init, /review) is sent as the
        # text it stands for, as the terminal sends it
        task = usercommands.expand(cwd, task.strip(), project=trusted, taken=ui.COMMANDS) or task.strip()
        (d / "task.md").write_text(session.context_block(cwd, project=trusted)
                                   + task + "\n", encoding="utf-8")
        rc, summary = ui.run_headless(d, console=console, json_out=json_out)
    if summary:
        # the answer is what stdout is for: `x=$(freehand -p ...)` must not take an error for one
        print(summary, file=sys.stdout if rc == 0 else sys.stderr)
    return rc


VALUE_OPTIONS = {"-p", "--print", "--model", "--effort", "--provider"}


def first_message(argv: list[str], commands: set[str]) -> tuple[list[str], str | None]:
    """`freehand "fix the failing test"`: a first word that is not a subcommand is treated as the session's first
    message. Returns the arguments without it, and the message."""
    i = 0
    while i < len(argv):
        arg = argv[i]
        if arg == "--":
            return argv, None
        if arg.startswith("-"):
            i += 2 if arg in VALUE_OPTIONS else 1
            if arg == "--resume" and i < len(argv) and not argv[i].startswith("-") and argv[i] not in commands:
                i += 1                                  # its optional session ID
            continue
        if arg in commands:
            return argv, None
        return argv[:i] + argv[i + 1:], arg
    return argv, None


def parse(parser: argparse.ArgumentParser, argv: list[str]) -> argparse.Namespace:
    """`mcp add NAME -- COMMAND ...`: before Python 3.12 argparse rejects what follows `--` once options came before
    it, so the server's command is taken off first and handed over as it is."""
    cut = argv.index("--") if "--" in argv else -1
    if cut > 0 and "mcp" in argv[:cut]:
        args = parser.parse_args(argv[:cut])
        if getattr(args, "action", None) == "add":
            args.argv = argv[cut + 1:]
            return args
    return parser.parse_args(argv)


def pick_session(cwd: Path, wanted: str | None, latest: bool) -> Path | None:
    from freehand import session
    if wanted:
        root = session.sessions_dir()
        matches = sorted(d for d in root.iterdir() if d.is_dir() and d.name.startswith(wanted)) if root.is_dir() else []
        if len(matches) != 1:
            print(f"No single session matches {wanted!r}." if not matches else f"{wanted!r} is ambiguous.", file=sys.stderr)
            return None
        return matches[0]
    found = session.for_cwd(cwd)
    if not found:
        print("No earlier session in this directory; starting a new one.", file=sys.stderr)
        return None
    if latest:
        return found[0]["path"]
    from freehand import style, tui, ui
    palette = style.PALETTES[style.detect(session.load_settings().get("theme"))]
    pick = tui.select("Resume a session", ui.session_rows(found), style=style.pt_style(palette),
                      subtitle="Esc starts a new session")
    return found[pick]["path"] if pick is not None else None


def run_interactive(cwd: Path, args: argparse.Namespace, overrides: dict[str, Any]) -> int:
    if not sys.stdin.isatty():
        print("The interactive session needs a terminal; use `freehand -p \"<task>\"` for scripts.", file=sys.stderr)
        return 2
    from freehand import session, ui
    d = pick_session(cwd, args.resume or None, args.cont) if (args.cont or args.resume is not None) else None
    resumed = d is not None
    if d is not None and getattr(args, "fork", False):   # --fork: go on in a copy; the session picked stays as it was
        before = d.name
        d = session.fork(d)
        print(f"Forked {before} into {d.name}.", file=sys.stderr)
    if d is None:
        if session.trust(cwd) is None and ask_trust(cwd) is None:
            return 0
        d = session.create(cwd, interactive=True, overrides=overrides)
    app = ui.Interactive(d, cwd, first=getattr(args, "first", None), overrides=overrides)
    if resumed:
        bound = ["service"] if "service" in overrides else []
        if bound:                                    # the transcript is in the session's provider format
            print("Ignored for a resumed session: --provider (/model moves it).", file=sys.stderr)
        for key, value in overrides.items():         # model and effort apply to it, without becoming defaults
            if key not in bound:
                app.agent.cfg[key] = value
    return app.run()


def cmd_sessions(args: argparse.Namespace) -> int:
    from freehand import session
    if args.action in ("rm", "export"):
        d = session.find(args.id) if args.id else None
        if d is None:
            print(f"No single session matches {args.id!r} (see `freehand sessions`).", file=sys.stderr)
            return 1
        if args.action == "export":
            from freehand import export
            html = args.html or bool(args.output and args.output.lower().endswith((".html", ".htm")))
            text = export.export_html(d) if html else session.export_markdown(d)
            if args.output:
                Path(args.output).write_text(text, encoding="utf-8")
                print(f"Exported to {args.output}")
            else:
                print(text)
            return 0
        if not args.yes and input(f"Delete session {d.name} ({session.info(d).get('title') or 'untitled'})? [y/N] ").lower() != "y":
            return 1
        import shutil
        from freehand.runtime import calltrace
        shutil.rmtree(d)
        shutil.rmtree(calltrace.trace_dir(d), ignore_errors=True)
        print(f"Deleted {d.name}")
        return 0
    rows = session.all_sessions()
    if not args.all:
        rows = [r for r in rows if r.get("cwd") == str(Path.cwd())]
    for r in rows[: args.limit]:
        m = r.get("meta") or {}
        when = time.strftime("%Y-%m-%d %H:%M", time.localtime(r["updated"]))
        where = f"  {r.get('cwd')}" if args.all else ""
        print(f"{r['id']}  {when}  {m.get('model_calls', 0):>4} calls  {m.get('input_tokens', 0) / 1e6:>6.2f}M in  "
              f"{(r.get('title') or '(untitled)')[:60]}{where}")
    if not rows:
        print("No sessions here yet." if not args.all else "No sessions yet.")
    return 0


def cmd_trace(args: argparse.Namespace) -> int:
    """What every model call of a session was sent and got back, from its log/trace (see runtime/calltrace.py)."""
    import json
    from freehand import session
    from freehand.runtime import calltrace
    if args.id:
        d = session.find(args.id)
    else:
        here = session.for_cwd(Path.cwd(), interactive_only=False)
        d = Path(here[0]["path"]) if here else None
    if d is None:
        print(f"No single session matches {args.id!r} (see `freehand sessions`)." if args.id
              else "No session here yet (pass a session ID).", file=sys.stderr)
        return 1
    r = calltrace.Reader(calltrace.trace_dir(d))
    if not r.requests:
        print(f"{d.name} has no call trace: sessions record one from this version of Freehand on.", file=sys.stderr)
        return 1
    if args.request is not None:
        if args.request not in r.requests:
            print(f"No request {args.request}; this session has 1 to {max(r.requests)}.", file=sys.stderr)
            return 1
        text = json.dumps(r.body(args.request), indent=1, ensure_ascii=False) + "\n"
        if args.output:
            Path(args.output).write_text(text, encoding="utf-8")
            print(f"Request {args.request} written to {args.output}"
                  + ("" if r.check(args.request) else " (it does NOT match the recorded hash)"))
        else:
            sys.stdout.write(text)
        return 0
    if args.verify:
        bad = [n for n in r.requests if not r.check(n)]
        print(f"{len(r.requests) - len(bad)} of {len(r.requests)} requests rebuild exactly as sent"
              + (f"; these do not: {', '.join(map(str, bad))}" if bad else ""))
        return 1 if bad else 0
    edits: dict[int, list[dict]] = {}
    for ev in r.edits:
        edits.setdefault(ev["turn"], []).append(ev)
    size = sum(f.stat().st_size for f in calltrace.trace_dir(d).iterdir()) / 1e6
    failed = sum(1 for rs in r.responses.values() for x in rs if not x.get("ok"))
    print(f"{d.name} · {len(r.requests)} requests ({failed} failed) · {sum(map(len, edits.values()))} context edits · "
          f"trace {size:.1f} MB")
    print(f"{'#':>4}  {'turn':>4}  {'items':>5}  {'new':>4}  outcome")
    for n, rec in r.requests.items():
        for ev in edits.pop(rec["turn"] - 1, []):      # an edit recorded in turn t is first sent with turn t + 1
            print(f"      edit ({ev['when']}): {len(ev['removed'])} items removed, {len(ev['added'])} written, "
                  f"{len(ev['after'])} in the transcript after it")
        outs = r.responses.get(n) or [{}]
        o = outs[-1]
        u = o.get("usage") or {}
        what = (f"ok · {u.get('input_tokens', 0):,} in, {u.get('output_tokens', 0):,} out" if o.get("ok")
                else f"failed: {o.get('status') or o.get('error_type') or 'no answer'}" if o else "no outcome (cut short)")
        print(f"{n:>4}  {rec['turn']:>4}  {rec['items']:>5}  {len(rec['add']):>4}  {what}")
    print("freehand trace ID --request N prints a request exactly as sent; --verify checks them all.")
    return 0


def cmd_skills(args: argparse.Namespace) -> int:
    """The skills a session started here would be told about, and where they are looked for."""
    from freehand import session
    cwd = Path.cwd()
    trusted = session.trust(cwd) is True
    found = session.skills(cwd, project=trusted)
    for s in found:
        print(f"{s['name']}  {s['description'][:100]}\n    {s['path']}")
    if not found:
        print("No skills. A skill is a directory with a SKILL.md that opens with `name:` and `description:`, in:")
        for d in session.skill_dirs(cwd, project=trusted):
            print(f"  {d}")
    if not trusted:
        print("This folder is not trusted, so its own skills are left out.")
    return 0


def cmd_mcp(args: argparse.Namespace) -> int:
    """The person's MCP servers: list, add, remove; and what the model runs from bash: tools, call."""
    import re

    from freehand import mcp, session
    settings = session.read_settings()
    raw = settings.get("mcp_servers") if isinstance(settings.get("mcp_servers"), dict) else {}
    known = mcp.servers(settings)
    action = args.action or "list"
    if action in ("list", "tools", "call") and os.environ.get("FREEHAND_SESSION"):
        from freehand import acp_mcp
        try:
            known = acp_mcp.servers(settings, Path(os.environ["FREEHAND_SESSION"]))
        except mcp.McpError as exc:
            print(exc, file=sys.stderr)
            return 1
    if action == "list":
        for name, spec in known.items():
            tag = " (persistent)" if spec.get("persistent") else ""
            label = "ACP session server" if "_acp_socket" in spec else mcp.describe(spec)
            print(f"{name}  {label}{tag}")
        if not known:
            print("No MCP servers. Add one with `freehand mcp add NAME -- COMMAND [ARGS...]` or "
                  "`freehand mcp add NAME --url URL`.")
        return 0
    if action == "add":
        pairs = {}
        for kind, items in (("env", args.env), ("headers", args.header)):
            bad = [i for i in items if "=" not in i]
            if bad:
                print(f"{bad[0]!r} is not NAME=VALUE.", file=sys.stderr)
                return 2
            pairs[kind] = dict(i.split("=", 1) for i in items)
        if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*", args.server):
            print("A server's name is letters, digits, `_`, `.` and `-`.", file=sys.stderr)
            return 2
        if bool(args.url) == bool(args.argv):
            print("Give either --url URL or, after `--`, the command that starts the server.", file=sys.stderr)
            return 2
        spec = ({"url": args.url, **({"headers": pairs["headers"]} if pairs["headers"] else {})} if args.url else
                {"command": args.argv[0], "args": args.argv[1:], **({"env": pairs["env"]} if pairs["env"] else {}),
                 **({"persistent": True} if getattr(args, "persistent", False) else {})})
        session.save_setting("mcp_servers", {**raw, args.server: spec})
        print(f"Added {args.server}: {mcp.describe(spec)}\nNew sessions are told about it; "
              f"`freehand mcp tools {args.server}` checks that it answers.")
        return 0
    if action == "remove":
        if args.server not in raw:
            print(f"No MCP server is called {args.server!r}.", file=sys.stderr)
            return 1
        session.save_setting("mcp_servers", {k: v for k, v in raw.items() if k != args.server})
        print(f"Removed {args.server}.")
        return 0
    spec = known.get(args.server)
    if spec is None:
        print(f"No MCP server is called {args.server!r}" + (f"; there are: {', '.join(known)}." if known else
              "; none is set up (`freehand mcp add`)."), file=sys.stderr)
        return 2
    if action == "_daemon":
        return mcp.serve_daemon(args.server, spec)
    try:
        if action == "call":
            text = sys.stdin.read() if args.arguments == "-" else args.arguments
            try:
                arguments = json.loads(text or "{}")
            except ValueError as exc:
                print(f"The arguments are not valid JSON ({exc}).", file=sys.stderr)
                return 2
            if not isinstance(arguments, dict):
                print("The arguments must be a JSON object, e.g. '{\"path\": \"README.md\"}'.", file=sys.stderr)
                return 2
        with mcp.open_client(args.server, spec, timeout=args.timeout) as client:
            if action == "call":
                result = client.call(args.tool, arguments)
                print(mcp.result_text(result))
                return 1 if result.get("isError") else 0
            tools = client.tools()
            if args.json:
                print(json.dumps(tools, ensure_ascii=False, indent=1))
            elif args.tool:
                tool = next((t for t in tools if t["name"] == args.tool), None)
                if tool is None:
                    print(f"{args.server} has no tool {args.tool!r}; it has: {', '.join(t['name'] for t in tools)}.",
                          file=sys.stderr)
                    return 1
                print(f"{tool['name']}\n{str(tool.get('description') or '').strip()}\n\nInput schema:\n"
                      + json.dumps(tool.get("inputSchema") or {}, ensure_ascii=False, indent=1))
            else:
                for t in tools:
                    first = (str(t.get("description") or "").strip().splitlines() or [""])[0]
                    print(f"{t['name']}  {first[:160]}")
                if not tools:
                    print(f"{args.server} offers no tools.")
    except mcp.McpError as exc:
        print(f"{args.server}: {exc}", file=sys.stderr)
        return 1
    return 0


def cmd_acp(args: argparse.Namespace) -> int:
    from freehand import acp
    overrides = {k: v for k, v in (("model", args.session_model), ("reasoning_effort", args.session_effort),
                                  ("service", args.provider)) if v}
    return acp.run(overrides)


def _dir_bytes(path: Path) -> int:
    total = 0
    if not path.exists():
        return 0
    if path.is_file():
        try:
            return path.stat().st_size
        except OSError:
            return 0
    for root, _, files in os.walk(path):
        for name in files:
            try:
                total += (Path(root) / name).stat().st_size
            except OSError:
                pass
    return total


def _fmt_bytes(n: int) -> str:
    for unit in ("B", "KB", "MB", "GB"):
        if n < 1024 or unit == "GB":
            return f"{n:.1f} {unit}" if unit != "B" else f"{n} B"
        n /= 1024  # type: ignore[assignment]
    return f"{n} B"


def _proxy_display(value: str) -> str:
    """Remove user information from a proxy URL before it is shown in a support diagnostic."""
    import re
    scheme = re.match(r"[A-Za-z][A-Za-z0-9+.-]*://", value)
    start = scheme.end() if scheme else 0
    # Up to the last "@", as urllib reads a proxy: a password may hold "#", "?", "/" or "@" without being encoded,
    # and such a setting works. Nothing is parsed, so a malformed value is shown rather than stopping the check.
    at = value.rfind("@")
    return f"{value[:start]}***{value[at:]}" if at >= start else value


def cmd_doctor(args: argparse.Namespace) -> int:
    """Offline environment and security self-check: zero API calls, zero cost."""
    import os as _os
    import stat

    from freehand import session
    ok = True

    def row(passed: bool | None, label: str, detail: str) -> None:
        nonlocal ok
        if passed is False:
            ok = False
        mark = "✓" if passed is True else "!" if passed is None else "✗"
        print(f"  {mark} {label:<16} {detail}")

    print(f"Freehand {__version__} doctor ({sys.platform}, Python {sys.version.split()[0]})")
    # 1. Git (needed for /undo snapshots and @file indexing)
    git_bin = shutil.which("git")
    if git_bin:
        ver = subprocess.run([git_bin, "--version"], capture_output=True, text=True, timeout=5).stdout.strip()
        row(True, "git", ver)
    else:
        row(None, "git", "not found (/undo snapshots disabled)")
    # 2. Shell
    shell_bin = shutil.which("bash") or shutil.which("sh")
    row(bool(shell_bin), "shell", shell_bin or "neither bash nor sh found on PATH")
    # 3. Credentials & private file permissions
    cfg = session.new_config(Path.cwd(), interactive=True)
    prob = session.credentials_problem(cfg)
    row(prob is None, "credentials",
        "configured" if prob is None else "not configured — run `freehand login` or set an API key")
    home = auth.home()
    for fname in ("auth.json", "web.json"):
        fp = home / fname
        if fp.exists():
            mode = stat.S_IMODE(fp.stat().st_mode)
            safe = (mode & 0o077) == 0
            row(safe, fname, f"mode {oct(mode)}" + ("" if safe else f" (too open; run `chmod 600 {fp}`)"))
    # 4. Proxy & tools
    proxies = [f"{k}={_proxy_display(_os.environ[k])}" for k in ("HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY")
               if _os.environ.get(k)]
    row(True, "proxy", ", ".join(proxies) if proxies else "none")
    editor = _os.environ.get("VISUAL") or _os.environ.get("EDITOR") or "unset"
    clip = ("osascript" if sys.platform == "darwin" else shutil.which("wl-paste") or shutil.which("xclip") or "none")
    row(True, "tools", f"editor={editor}, clipboard={clip}, node={'yes' if shutil.which('node') else 'no'}")
    # 5. Disk usage under ~/.freehand
    sizes = {name: _dir_bytes(home / name) for name in ("sessions", "trace", "snapshots", "trash", "web.log")}
    total = sum(sizes.values())
    parts = ", ".join(f"{k} {_fmt_bytes(v)}" for k, v in sizes.items() if v)
    detail = f"{_fmt_bytes(total)} ({parts})" if parts else "0 B (empty)"
    row(None if total > 1_000_000_000 else True, "disk", detail + (" — run `freehand gc`" if total > 1e9 else ""))
    return 0 if ok else 1


def cmd_gc(args: argparse.Namespace) -> int:
    """Reclaim disk space under ~/.freehand (old trash, orphan traces, stale snapshots, rotated logs, old outputs)."""
    from freehand import session
    home = auth.home()
    cutoff = time.time() - max(0.0, float(args.days)) * 86400.0
    dry = bool(args.dry_run)
    freed = 0
    actions: list[str] = []

    def remove(path: Path, label: str) -> None:
        nonlocal freed
        size = _dir_bytes(path)
        freed += size
        actions.append(f"  {'would remove' if dry else 'removed'} {label} ({_fmt_bytes(size)})")
        if not dry:
            if path.is_dir() and not path.is_symlink():
                shutil.rmtree(path, ignore_errors=True)
            else:
                path.unlink(missing_ok=True)

    # 1. Trash entries older than --days
    trash = home / "trash"
    trashed_ids: set[str] = set()
    if trash.is_dir():
        for entry in sorted(trash.iterdir()):
            try:
                try:
                    trashed_at = (entry / session.TRASHED_AT).stat().st_mtime
                except (FileNotFoundError, NotADirectoryError):
                    trashed_at = entry.stat().st_mtime
                if trashed_at < cutoff:
                    remove(entry, f"trash/{entry.name}")
                else:
                    # A session in the trash can still be moved back, so its trace stays with it. A name clash in
                    # the trash adds "-<unix time>" to the session's name.
                    name = entry.name
                    trashed_ids.add(name)
                    head, _, tail = name.rpartition("-")
                    if head and tail.isdigit() and len(tail) == 10:
                        trashed_ids.add(head)
            except OSError:
                pass
    # 2. Orphaned traces (session deleted)
    sess_dir = session.sessions_dir()
    known_ids = {d.name for d in sess_dir.iterdir() if d.is_dir()} if sess_dir.is_dir() else set()
    known_ids |= trashed_ids
    trace_root = home / "trace"
    if trace_root.is_dir():
        for entry in sorted(trace_root.iterdir()):
            if entry.is_dir() and entry.name not in known_ids:
                remove(entry, f"trace/{entry.name} (orphaned)")
    # 3. Large tool outputs in sessions older than --days
    if sess_dir.is_dir():
        for entry in sorted(sess_dir.iterdir()):
            out_dir = entry / "log" / "outputs"
            if not out_dir.is_dir():
                continue
            try:
                mtime = (entry / ".state" / "meta.json").stat().st_mtime if (
                    entry / ".state" / "meta.json").exists() else entry.stat().st_mtime
            except OSError:
                continue
            if mtime < cutoff and any(out_dir.iterdir()):
                remove(out_dir, f"sessions/{entry.name}/log/outputs")
    # 4. Stale snapshot repos (workdir gone) + git gc --auto on active ones
    snaps = home / "snapshots"
    if snaps.is_dir():
        for repo in sorted(snaps.iterdir()):
            if not repo.is_dir():
                continue
            wf = repo / "workdir"
            if wf.is_file():
                target = Path(wf.read_text(encoding="utf-8", errors="replace").strip())
                # An unmounted drive looks like a deleted project, so the repo also has to be old.
                if not target.exists() and repo.stat().st_mtime < cutoff:
                    remove(repo, f"snapshots/{repo.name} (missing workdir)")
                    continue
            if not dry and shutil.which("git") and (repo / "HEAD").exists():
                subprocess.run(["git", f"--git-dir={repo}", "gc", "--auto", "--quiet"],
                               capture_output=True, timeout=60)
    # 5. Rotated web.log.*
    for old_log in sorted(home.glob("web.log.*")):
        remove(old_log, old_log.name)

    if actions:
        print("\n".join(actions))
        print(f"{'Would free' if dry else 'Freed'} {_fmt_bytes(freed)}.")
    else:
        print(f"Nothing to clean (threshold: {args.days:g} days).")
    return 0


def cmd_stats(args: argparse.Namespace) -> int:
    from freehand import stats
    by = stats.collect(args.days)
    print(f"Token use in the last {args.days:g} days (Freehand sessions; Codex and Claude Code from their local logs)")
    for line in stats.report(by, args.by_model):
        print(line)
    if not by:
        print("Nothing recorded in this period.")
    return 0


def update_command(prefix: Path, package_file: Path) -> list[str] | None:
    """How to upgrade this installation, judged by what installed it; None for a source checkout."""
    if "site-packages" not in package_file.resolve().parts:
        return None
    if (prefix / "uv-receipt.toml").exists():
        return ["uv", "tool", "upgrade", DIST]
    if (prefix / "pipx_metadata.json").exists():
        return ["pipx", "upgrade", DIST]
    # pip keeps an installation from a Git URL whose version has not changed, which is most new commits
    return [sys.executable, "-m", "pip", "install", "--upgrade", "--force-reinstall", SOURCE]


def cmd_update(args: argparse.Namespace) -> int:
    import freehand
    cmd = update_command(Path(sys.prefix), Path(freehand.__file__))
    if cmd is None:
        print(f"Freehand {__version__} runs from a source checkout at {Path(freehand.__file__).resolve().parents[2]}; "
              "update it with git pull.")
        return 0
    if not shutil.which(cmd[0]) and not Path(cmd[0]).is_absolute():
        print(f"Freehand was installed with {cmd[0]}, which is not on PATH. Run: {' '.join(cmd)}", file=sys.stderr)
        return 1
    print(f"Freehand {__version__}: {' '.join(cmd)}")
    return subprocess.call(cmd)


def main(argv: list[str] | None = None) -> int:
    raw = sys.argv[1:] if argv is None else list(argv)
    if sys.platform == "win32" and not any(a in ("-h", "--help", "--version") for a in raw):
        print(
            "Freehand does not run natively on Windows yet (it requires POSIX bash).\n"
            "Run Freehand inside WSL2 instead:\n"
            "  1. PowerShell: wsl --install\n"
            "  2. Inside WSL2: "
            "curl -LsSf https://raw.githubusercontent.com/microsoft/FreeHand/main/install.sh | sh",
            file=sys.stderr,
        )
        return 2
    parser = argparse.ArgumentParser(prog="freehand", description="An agent harness that leaves the decisions to the model. "
                                     "Run without a command for an interactive session in the current directory.")
    parser.add_argument("--version", action="version", version=f"freehand {__version__}")
    parser.add_argument("-p", "--print", dest="task", metavar="TASK", help="run TASK without the interactive UI; "
                        "activity goes to stderr, the final summary to stdout. `-p -` reads TASK from standard input")
    parser.add_argument("--json", action="store_true", help="with -p: print one JSON event per line on stdout "
                        "(text, tool_start, tool_end, context_edit, ..., then result)")
    parser.add_argument("-c", "--continue", dest="cont", action="store_true",
                        help="continue the most recent session in this directory (with -p: TASK is its next message)")
    parser.add_argument("--resume", nargs="?", const="", metavar="SESSION",
                        help="resume a session by ID (prefix), or pick one from this directory")
    parser.add_argument("--fork", "--fork-session", dest="fork", action="store_true",
                        help="with --resume or -c: go on in a copy of the session, leaving it as it was")
    parser.add_argument("--model", dest="session_model", help="model for this session")
    parser.add_argument("--effort", dest="session_effort", choices=["none", "low", "medium", "high", "xhigh", "max"],
                        help="reasoning effort for this session, among those the model takes (none: thinking off)")
    parser.add_argument("--provider", choices=list(services.NAMES),
                        help="chatgpt (your ChatGPT plan) or opencode (OpenCode Go)")
    sub = parser.add_subparsers(dest="command")
    p = sub.add_parser("login", help="connect a provider: `login` for your ChatGPT plan, `login opencode` to paste "
                                     "an OpenCode Go key")
    p.add_argument("service", nargs="?", default="chatgpt", choices=list(services.NAMES))
    p.add_argument("--default", action="store_true", help="make this the provider of new sessions")
    p.add_argument("--no-browser", action="store_true", help="chatgpt: print the sign-in link instead of opening it")
    p.add_argument("--new-account", action="store_true", help="chatgpt: sign in with another account")
    p.add_argument("--port", type=int, default=auth.DEFAULT_PORT, help="chatgpt: local port for the sign-in callback")
    p.set_defaults(func=cmd_login)
    p = sub.add_parser("logout", help="disconnect a provider")
    p.add_argument("service", nargs="?", default="chatgpt", choices=list(services.NAMES))
    p.set_defaults(func=cmd_logout)
    sub.add_parser("status", help="show the sign-in and which API keys are there").set_defaults(func=cmd_status)
    p = sub.add_parser("models", help="list and search the connected providers' models, or sync pricing")
    p.add_argument("query", nargs="?", help="words matching the provider or the model, e.g. \"go glm\"")
    p.add_argument("--provider", choices=list(services.NAMES), help="only this provider")
    p.add_argument("--sync", action="store_true",
                   help="refresh models.json context windows and pricing from the model catalog (models.dev)")
    p.add_argument("--catalog-url", help="override the catalog JSON URL for --sync")
    p.set_defaults(func=cmd_models)
    p = sub.add_parser("sessions", help="list, export or delete sessions")
    p.add_argument("action", nargs="?", choices=["list", "export", "rm"], default="list")
    p.add_argument("id", nargs="?", help="session ID (a unique prefix is enough)")
    p.add_argument("--all", action="store_true", help="list sessions from every directory")
    p.add_argument("--limit", type=int, default=30)
    p.add_argument("-o", "--output", help="export: write to this file instead of stdout (.html for a web page)")
    p.add_argument("--html", action="store_true", help="export: a self-contained web page instead of Markdown")
    p.add_argument("-y", "--yes", action="store_true", help="rm: do not ask")
    p.set_defaults(func=cmd_sessions)
    p = sub.add_parser("trace", help="what each model call of a session was sent and got back")
    p.add_argument("id", nargs="?", help="session ID (a unique prefix; default: the latest session here)")
    p.add_argument("--request", type=int, help="print request N exactly as it was sent (JSON)")
    p.add_argument("--verify", action="store_true", help="rebuild every request and check it against its hash")
    p.add_argument("-o", "--output", help="--request: write to this file instead of stdout")
    p.set_defaults(func=cmd_trace)
    sub.add_parser("skills", help="list the skills a session here is told about").set_defaults(func=cmd_skills)
    p = sub.add_parser("mcp", help="MCP servers: list, add, remove; `tools` and `call` reach one from a command")
    p.set_defaults(func=cmd_mcp)
    m = p.add_subparsers(dest="action")
    m.add_parser("list", help="the servers in config.json")
    a = m.add_parser("add", help="add a server: `add NAME -- COMMAND [ARGS...]` or `add NAME --url URL`")
    a.add_argument("server", metavar="NAME")
    a.add_argument("--url", help="a server reached over HTTP")
    a.add_argument("--header", action="append", default=[], metavar="NAME=VALUE",
                   help="a header for --url; ${VAR} is taken from the environment at each call")
    a.add_argument("--env", action="append", default=[], metavar="NAME=VALUE",
                   help="a variable for the server's process; ${VAR} is taken from the environment at each call")
    a.add_argument("--persistent", action="store_true",
                   help="keep a stdio server running in the background across calls (idle timeout 5 min)")
    a.add_argument("argv", nargs="*", metavar="COMMAND", help="after `--`: the command that starts the server")
    m.add_parser("remove", help="remove a server").add_argument("server", metavar="NAME")
    d_mcp = m.add_parser("_daemon", help=argparse.SUPPRESS)
    d_mcp.add_argument("server", metavar="NAME")
    t = m.add_parser("tools", help="a server's tools; with a tool's name, its description and input schema")
    t.add_argument("server", metavar="NAME")
    t.add_argument("tool", nargs="?")
    t.add_argument("--json", action="store_true", help="every tool with its schema, as JSON")
    c = m.add_parser("call",
                     help="call a tool: `call NAME TOOL '{\"key\": \"value\"}'` (`-` reads the JSON from stdin)")
    c.add_argument("server", metavar="NAME")
    c.add_argument("tool")
    c.add_argument("arguments", nargs="?", default="{}")
    for x in (t, c):
        x.add_argument("--timeout", type=float, default=120.0, help="seconds to wait for the server (default 120)")
    sub.add_parser("acp", help="ACP v1 agent over stdio for editors and other clients").set_defaults(func=cmd_acp)
    p = sub.add_parser("stats", help="token use: Freehand, and Codex and Claude Code from their local logs")
    p.add_argument("--days", type=float, default=7, help="period in days (default 7)")
    p.add_argument("--by-model", action="store_true", help="one row per tool and model")
    p.set_defaults(func=cmd_stats)
    sub.add_parser("doctor", help="offline environment and security self-check (no API calls)").set_defaults(
        func=cmd_doctor)
    p = sub.add_parser("gc", help="reclaim disk space under ~/.freehand (old trash, orphan traces, snapshots)")
    p.add_argument("--days", type=float, default=30,
                   help="clean trash and outputs older than this many days (default 30)")
    p.add_argument("--dry-run", action="store_true", help="show what would be removed without deleting anything")
    p.set_defaults(func=cmd_gc)
    sub.add_parser("update", help="upgrade Freehand with the tool that installed it (uv, pipx or pip)").set_defaults(
        func=cmd_update)
    p = sub.add_parser("check", help="live check of a provider or sign-in with a tiny agent run")
    p.add_argument("service", nargs="?", choices=list(services.NAMES), help="default: the provider of new sessions")
    p.add_argument("--provider", default=argparse.SUPPRESS, choices=list(services.NAMES))
    p.add_argument("--model", help=f"model slug (default: preset model, or {CHECK_MODEL} on ChatGPT)")
    p.add_argument("--effort", default="low", choices=["low", "medium", "high"], help="reasoning effort (default low)")
    p.set_defaults(func=cmd_check)
    commands = set(sub.choices)
    rest, first = first_message(sys.argv[1:] if argv is None else list(argv), commands)
    args = parse(parser, rest)
    args.first = first
    if first is not None and args.task is not None:
        parser.error(f"give the task once: after -p, or as {first!r} without -p")
    from freehand import session
    try:
        session.read_settings()
    except session.SettingsError as exc:             # going on would mean the defaults, and writing over the file
        print(exc, file=sys.stderr)
        return 2
    if args.command:
        return int(args.func(args))
    cwd = Path.cwd()
    overrides = {k: v for k, v in (("model", args.session_model), ("reasoning_effort", args.session_effort),
                                    ("service", args.provider)) if v}
    if args.session_effort and not (args.cont or args.resume is not None):
        probe = session.new_config(cwd, interactive=False,
                                   overrides={k: v for k, v in overrides.items() if k != "reasoning_effort"})
        offered = session.model_efforts(probe)
        if args.session_effort not in offered:
            print(f"{probe.get('model')} takes the reasoning effort {', '.join(offered)}." if offered else
                  f"The reasoning effort of {probe.get('model')} cannot be set.", file=sys.stderr)
            return 2
    if args.task is not None:
        return run_print(args.task, cwd, overrides, args.json, cont=args.cont, resume=args.resume)
    return run_interactive(cwd, args, overrides)

if __name__ == "__main__":
    sys.exit(main())
