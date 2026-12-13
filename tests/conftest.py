import argparse
import hashlib
import os

import pytest


def shard(value):
    try:
        index, count = (int(part) for part in value.split("/"))
        if 1 <= index <= count:
            return index, count
    except ValueError:
        pass
    raise argparse.ArgumentTypeError("shard must be INDEX/COUNT with 1 <= INDEX <= COUNT")


def pytest_addoption(parser):
    parser.addoption("--suite", choices=("all", "core", "browser"), default="all",
                     help="Run all tests, non-browser tests, or real-browser tests")
    parser.addoption("--shard", type=shard, help="Run one deterministic shard, e.g. 1/3")


@pytest.hookimpl(tryfirst=True)
def pytest_collection_modifyitems(config, items):
    suite, partition = config.getoption("--suite"), config.getoption("--shard")
    selected, deselected = [], []
    for item in items:
        if "chrome_binary" in item.fixturenames:
            item.add_marker(pytest.mark.browser)
        browser = item.get_closest_marker("browser") is not None
        keep = suite == "all" or browser == (suite == "browser")
        if keep and partition:
            index, count = partition
            bucket = int.from_bytes(hashlib.sha256(item.nodeid.encode()).digest()[:8], "big") % count
            keep = bucket == index - 1
        (selected if keep else deselected).append(item)
    if deselected:
        config.hook.pytest_deselected(items=deselected)
        items[:] = selected


def pytest_sessionstart(session):
    # No test, nor a process it starts, may open the person's browser or reach the real sign-in service.
    os.environ["BROWSER"] = "/usr/bin/true"
    os.environ["FREEFLIGHT_AUTH_BASE"] = "http://127.0.0.1:9"
    # A shell without job control starts a background job (`pytest &`) with SIGINT ignored, and every process the
    # tests start would inherit that: the tests that interrupt one would then wait for an exit that never comes.
    import signal
    if signal.getsignal(signal.SIGINT) is signal.SIG_IGN:
        signal.signal(signal.SIGINT, signal.default_int_handler)


@pytest.fixture(autouse=True)
def isolated_home(tmp_path, monkeypatch):
    """Never read or write the real ~/.freeflight (a real sign-in must not reach the fake servers)."""
    home = tmp_path / "freeflight-home"
    monkeypatch.setenv("FREEFLIGHT_HOME", str(home))
    monkeypatch.setenv("FREEFLIGHT_AUTH_BASE", "http://127.0.0.1:9")    # a test with a fake sign-in sets its own
    monkeypatch.setenv("BROWSER", "/usr/bin/true")
    monkeypatch.setattr("webbrowser.open", lambda *args, **kwargs: True)
    monkeypatch.delenv("OPENAI_API_KEY", raising=False)      # tests talk to fake servers only
    monkeypatch.delenv("OPENCODE_API_KEY", raising=False)
    monkeypatch.setenv("FREEFLIGHT_OPENCODE_BASE", "http://127.0.0.1:9/inference/go")    # never the real service
    # naming a session takes a model call of its own, which scripted fake servers do not expect; tests of it turn it on
    monkeypatch.setattr("freeflight.session.auto_titles", lambda: False)
    # nor a model list fetched ahead of a picker (the tests of it turn it on); each test starts with none kept
    monkeypatch.setattr("freeflight.ui.WARM", False)
    monkeypatch.setattr("freeflight.ui.model_lists", {})
    return home
