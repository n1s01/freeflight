"""Single, optional requests to local scripted providers; nothing here contacts a model service."""
from __future__ import annotations

import json
import threading

import pytest

from fake_providers import FakeAnthropic, FakeChat, text, tool_use
from fakes import FakeResponses, call, say
from repl_driver import wait_until
from freeflight import suggestions
from freeflight.runtime.agent import Agent


def finished(manager):
    wait_until(lambda: manager.saved.get("status") != "pending", what="the background suggestion")
    return manager.saved


@pytest.mark.parametrize("provider", ["openai-responses", "openai-chat", "anthropic"])
@pytest.mark.parametrize("tools", [False, True])
def test_one_tool_free_request_uses_public_text_and_never_executes_tools(tmp_path, monkeypatch, provider, tools):
    command = f"touch {tmp_path / 'MUST_NOT_EXIST'}"
    question = "Can you add a regression test?"
    script = {"openai-responses": [[call("bash", 1, command=command)] if tools else [say(question)]],
              "openai-chat": [{"tool_calls": [("bash", {"command": command})]} if tools else {"content": question}],
              "anthropic": [[tool_use("bash", 1, command=command)] if tools else [text(question)]]}[provider]
    srv = {"openai-responses": FakeResponses, "openai-chat": FakeChat, "anthropic": FakeAnthropic}[provider](script)
    monkeypatch.setattr(Agent, "credentials", lambda self, force_refresh=False: ("test-key", "api_key"))
    published = []
    manager = suggestions.Suggestions(tmp_path / "suggestion.json", published.append)
    cfg = {"provider": provider, "api_base": srv.url, "model": "claude-opus-5-5" if provider == "anthropic" else "fake",
           "progress_updates": True, "request_extra": {"tools": [{"name": "unwanted"}], "model": "wrong"}}
    entries = [{"type": "user", "text": "Fix this failure", "pictures": ["private image"]},
               {"type": "tool", "output": "private tool output"}, {"type": "thought", "text": "private reasoning"},
               {"type": "assistant", "text": "Fixed it. I can add a regression test if you like."}]
    try:
        manager.request("turn-1", cfg, entries)
        assert finished(manager) == {"turn": "turn-1", "status": "empty" if tools else "ready",
                                     "text": "" if tools else question}
        wait_until(lambda: published, what="the suggestion event")
        assert published == [manager.saved]
        # The same turn, reopening it, and even a service restart all reuse the attempt.
        manager.request("turn-1", cfg, entries)
        reopened = suggestions.Suggestions(manager.path, published.append)
        assert reopened.request("turn-1", cfg, entries) == manager.saved
        assert len(srv.requests) == 1
        request = srv.requests[0]
        assert request["tools"] == [] and request["model"] == cfg["model"]
        wire = json.dumps(request)
        assert "Fix this failure" in wire and "Fixed it." in wire
        assert "private" not in wire and "## Progress updates" not in wire
        assert not (tmp_path / "MUST_NOT_EXIST").exists()
        assert cfg["progress_updates"] is True and cfg["request_extra"]["model"] == "wrong"
    finally:
        manager.cancel()
        srv.close()


def test_context_is_bounded_and_only_recent_public_messages_are_sent():
    entries = [{"type": "user", "text": "old message"}] + [
        {"type": "assistant" if i % 2 else "user", "text": str(i) + "x" * 10000} for i in range(20)]
    packed = suggestions.context(entries + [{"type": "tool", "text": "private output"}])
    assert len(packed) <= suggestions.MAX_CONTEXT_CHARS
    assert 1 <= len(json.loads(packed)) <= 8
    assert "old message" not in packed and "private" not in packed


@pytest.mark.parametrize("reply", ["", "  ", "x" * 161, "one\ntwo", "```bad```", "# Heading", "- Option"])
def test_empty_or_malformed_suggestions_are_not_displayed(reply):
    assert suggestions.clean(reply) == ""


def test_pending_on_service_restart_and_cancellation_before_request_do_not_retry(tmp_path):
    path = tmp_path / "suggestion.json"
    path.write_text(json.dumps({"turn": "one", "status": "pending", "text": ""}))
    manager = suggestions.Suggestions(path, lambda _: None)
    assert manager.request("one", {}, []) == {"turn": "one", "status": "cancelled", "text": ""}
    manager.cancel("two")
    assert manager.request("two", {}, []) == {"turn": "two", "status": "cancelled", "text": ""}


@pytest.mark.parametrize("timeout", [False, True])
def test_running_request_can_be_cut_and_late_results_are_discarded(tmp_path, monkeypatch, timeout):
    started, release = threading.Event(), threading.Event()
    cancelled = []
    original_cancel = Agent.cancel

    def cancel(agent):
        cancelled.append(True)
        original_cancel(agent)

    def credentials(agent, force_refresh=False):
        started.set()
        release.wait(5)
        return "test-key", "api_key"

    monkeypatch.setattr(Agent, "credentials", credentials)
    monkeypatch.setattr(Agent, "cancel", cancel)
    monkeypatch.setattr(suggestions, "TIMEOUT_S", 0.1 if timeout else 10)
    manager = suggestions.Suggestions(tmp_path / "suggestion.json", lambda _: None)
    manager.request("one", {"api_base": "http://127.0.0.1:1"}, [])
    try:
        assert started.wait(5)
        if timeout:
            wait_until(lambda: cancelled, what="the timeout to cancel the request")
        else:
            manager.cancel("one")
            assert cancelled
        release.set()
        wait_until(lambda: manager.agent is None, what="the cancelled job to clean up")
        assert finished(manager)["status"] == "cancelled" and not manager.saved["text"]
    finally:
        release.set()
        manager.cancel()


def test_failure_is_silent_and_does_not_retry_even_if_model_settings_allow_retries(tmp_path, monkeypatch):
    srv = FakeChat([("error", 503, {"error": {"message": "test unavailable"}})])
    monkeypatch.setattr(Agent, "credentials", lambda self, force_refresh=False: ("test-key", "api_key"))
    manager = suggestions.Suggestions(tmp_path / "suggestion.json", lambda _: None)
    try:
        cfg = {"provider": "openai-chat", "model": "fake", "api_base": srv.url, "request_max_retries": 100,
               "stream_max_retries": 100, "unbounded_connection_retries": True}
        manager.request("one", cfg, [])
        assert finished(manager)["status"] == "failed"
        assert manager.request("one", cfg, [])["status"] == "failed"
        assert len(srv.requests) == 1
    finally:
        manager.cancel()
        srv.close()
