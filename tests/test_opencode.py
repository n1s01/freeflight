"""OpenCode Go: the model list decides the API, requests identify the client, and models are searched and switched."""
import argparse
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from fakes import load_runtime, send_json
from freeflight import cli, services, session, ui
from freeflight.runtime import auth, opencode

KEY = "go-test-key"


def entry(slug, api, *, kind="chat", tools=True, efforts=("low", "high"), field=None):
    return {"id": slug, "name": slug.upper(), "type": kind, "recommended_api": api,
            "api": {api: {"compatibility": {"reasoning_field": field} if field else {}}},
            "capabilities": {"tools": {"supported": tools}, "reasoning": {"effort": list(efforts)}},
            "limit": {"context": 1000, "output": 100},
            "cost": {"text": {"input": {"price": 1.0, "cache": {"read": 0.5}}, "output": {"price": 2.0}}}}


LISTED = [entry("glm-5.3", "chat-completions", field="reasoning_content"), entry("gpt-6-luna", "responses"),
          entry("claude-haiku-5-5", "messages"), entry("gemini-4-argon", "interactions"),
          entry("embed-1", "embeddings", kind="embedding"), entry("no-tools", "chat-completions", tools=False)]


class Go(BaseHTTPRequestHandler):
    seen: list = []

    def log_message(self, *args):
        pass

    def do_GET(self):
        self.seen.append((self.path, dict(self.headers), None))
        if self.path.endswith("/v1/usage"):
            ok = self.headers.get("Authorization") == f"Bearer {KEY}"
            return send_json(self, 200 if ok else 401, {})
        send_json(self, 200, {"data": LISTED})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.seen.append((self.path, dict(self.headers), body))
        if self.path.endswith("/chat/completions"):
            reply = {"choices": [{"message": {"role": "assistant", "content": "from chat"}, "finish_reason": "stop"}]}
        else:
            reply = {"status": "completed", "output": [{"type": "message", "role": "assistant",
                     "content": [{"type": "output_text", "text": "from responses"}]}], "usage": {}}
        send_json(self, 200, reply)


@pytest.fixture
def go(monkeypatch):
    server = ThreadingHTTPServer(("127.0.0.1", 0), Go)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    Go.seen = []
    monkeypatch.setenv("FREEFLIGHT_OPENCODE_BASE", f"http://127.0.0.1:{server.server_address[1]}/go")
    auth.Store().set_api_key(opencode.KEY_ENV, KEY)
    yield Go
    server.shutdown()
    server.server_close()


def test_the_list_keeps_tool_models_and_each_takes_its_own_api(go):
    assert [m.id for m in services.models(services.OPENCODE, fresh=True)] == [
        "glm-5.3", "gpt-6-luna", "claude-haiku-5-5", "gemini-4-argon"]
    reached = {m: opencode.route(m) for m in ("glm-5.3", "gpt-6-luna", "claude-haiku-5-5", "gemini-4-argon")}
    assert [r["provider"] for r in reached.values()] == ["openai-chat", "openai-responses", "anthropic", "openai-chat"]
    assert reached["claude-haiku-5-5"]["api_base"].endswith("/go/anthropic")
    assert reached["glm-5.3"]["api_base"].endswith("/go/openai/v1") and reached["glm-5.3"]["send_reasoning"] is True


@pytest.mark.parametrize("model, path, reply", [("glm-5.3", "/go/openai/v1/chat/completions", "from chat"),
                                                ("gpt-6-luna", "/go/openai/v1/responses", "from responses")])
def test_a_request_carries_the_key_our_own_user_agent_and_one_session_id(go, tmp_path, model, path, reply):
    d = session.create(tmp_path, interactive=False, overrides={"service": "opencode", "model": model,
                                                              "stream": False})
    (d / "task.md").write_text("hi\n")
    assert load_runtime(d).Agent(d).run() == 0
    sent = [(p, {k.lower(): v for k, v in h.items()}, b) for p, h, b in go.seen if b is not None]
    assert [p for p, _, _ in sent] == [path]
    headers, body = sent[0][1], sent[0][2]
    assert headers["authorization"] == f"Bearer {KEY}" and headers["user-agent"].startswith("freeflight")
    assert headers["x-opencode-session"] and body["model"] == model
    meta = json.loads((d / ".state" / "meta.json").read_text())
    assert headers["x-opencode-session"].replace("-", "") == meta["session_id"].replace("-", "")
    assert meta["finish_summary"] == reply


def test_the_key_is_not_sent_to_an_address_that_is_not_the_service(go, tmp_path):
    d = session.create(tmp_path, interactive=False, overrides={"service": "opencode", "model": "glm-5.3"})
    agent = load_runtime(d).Agent(d)
    agent.load_config()
    assert agent.credentials() == (KEY, "api_key")
    agent.cfg["api_base"] = "http://elsewhere.example/openai/v1"
    assert agent.credentials() == (None, "none")


def test_search_matches_the_provider_and_the_model_and_groups_by_provider():
    listed = [services.Model("opencode", "glm-5.3", "GLM-5.3"), services.Model("chatgpt", "gpt-6.1-sol", "GPT-6.1 Sol"),
              services.Model("opencode", "kimi-k3", "Kimi K3"), services.Model("opencode", "gpt-6-luna", "GPT-6 Luna")]

    def found(query):
        return [listed[i].id for i in services.search(query, listed)]

    assert found("") == ["gpt-6.1-sol", "glm-5.3", "kimi-k3", "gpt-6-luna"]
    assert found("go gpt") == ["gpt-6-luna"] and found("chatgpt") == ["gpt-6.1-sol"]
    assert found("kimi3") == ["kimi-k3"] and found("glm53") == ["glm-5.3"] and found("go sol") == []


def test_switching_models_moves_the_session_to_the_api_the_model_takes(go, tmp_path):
    d = session.create(tmp_path, interactive=True, overrides={"service": "opencode", "model": "glm-5.3"})
    agent = load_runtime(d).Agent(d)
    agent.load_config()
    agent.load_prompt()
    agent.provider = ui.providers.get(agent.cfg["provider"])
    agent.items = [agent.provider.user([{"type": "input_text", "text": "keep me"}])]
    changes = session.switch_model(agent, services.OPENCODE, "gpt-6-luna")
    assert changes["provider"] == agent.provider.name == "openai-responses"
    assert "keep me" in json.dumps(agent.items)


def test_login_saves_only_a_key_the_service_accepts(go, monkeypatch, capsys):
    auth.Store().set_api_key(opencode.KEY_ENV, None)
    args = argparse.Namespace(service="opencode", default=False)
    monkeypatch.setattr("sys.stdin.readline", lambda: "wrong\n")
    monkeypatch.setattr("sys.stdin.isatty", lambda: False)
    assert cli.cmd_login(args) == 1 and not services.connected()
    monkeypatch.setattr("sys.stdin.readline", lambda: KEY + "\n")
    assert cli.cmd_login(args) == 0 and services.connected() == ["opencode"]
    assert session.load_settings()["service"] == "opencode"
    out = capsys.readouterr()
    assert KEY not in out.out + out.err
