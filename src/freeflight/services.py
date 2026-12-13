"""The providers a person can connect, their models, and the config that reaches each model."""
from __future__ import annotations

import os
from typing import Any, NamedTuple

from freeflight.runtime import auth, opencode, providers

CHATGPT, OPENCODE = "chatgpt", "opencode"
NAMES = {CHATGPT: "ChatGPT", OPENCODE: "OpenCode Go"}
OPENAI_BASE = providers.Responses.api_base
CHATGPT_MODEL = "gpt-6.1-sol"


class Model(NamedTuple):
    service: str
    id: str
    name: str


def connected() -> list[str]:
    """The providers this computer is signed in to, in the order they are listed."""
    found = []
    if auth.Store().has_login():
        found.append(CHATGPT)
    if providers.api_key(opencode.KEY_ENV):
        found.append(OPENCODE)
    return found


def of(cfg: dict[str, Any]) -> str | None:
    """The provider a session's config points at; None for a bare address set by hand in config.json."""
    if cfg.get("auth") == opencode.AUTH:
        return OPENCODE
    if cfg.get("auth") in ("none", "api_key"):
        return None
    base = str(cfg.get("api_base") or OPENAI_BASE).rstrip("/")
    if cfg.get("auth") == "chatgpt" or (base == OPENAI_BASE and str(cfg.get("provider") or providers.RESPONSES)
                                        == providers.RESPONSES):
        return CHATGPT
    return None


def default_model(service: str) -> str:
    return opencode.DEFAULT_MODEL if service == OPENCODE else CHATGPT_MODEL


def route(service: str, model: str) -> dict[str, Any]:
    """The settings that reach *model* at *service*."""
    if service == OPENCODE:
        return opencode.route(model)
    if service != CHATGPT:
        raise ValueError(f"unknown provider {service!r}; choose chatgpt or opencode")
    return {"provider": providers.RESPONSES, "api_base": OPENAI_BASE, "auth": "chatgpt", "api_key_env": None,
            "send_reasoning": "auto", "pricing_per_token": None}


def models(service: str, fresh: bool = False) -> list[Model]:
    """The models *service* offers now, from its own API."""
    if service == OPENCODE:
        listed = opencode.models(fresh)
        if not listed:
            raise auth.AuthError("Could not load the OpenCode Go model list. Check the network.")
        return [Model(OPENCODE, slug, str(info.get("name") or slug)) for slug, info in listed.items()]
    from freeflight import session
    token = auth.Store().access_token()
    base = os.environ.get("FREEFLIGHT_OPENAI_BASE") or OPENAI_BASE        # the variable exists for tests
    return [Model(CHATGPT, m["slug"], str(m.get("display_name") or m["slug"]))
            for m in session.refresh_models(token, base, timeout=8)
            if m.get("visibility", "list") == "list" and m.get("slug")]


def all_models(fresh: bool = False) -> tuple[list[Model], dict[str, str]]:
    """Every connected provider's models, and for each provider that could not be asked, why."""
    found: list[Model] = []
    failed: dict[str, str] = {}
    for service in connected():
        try:
            found += models(service, fresh)
        except (OSError, ValueError, auth.AuthError) as exc:
            failed[service] = str(exc) or type(exc).__name__
    return found, failed


def _squash(text: str) -> str:
    return "".join(c for c in text.lower() if c.isalnum())


def _subsequence(needle: str, hay: str) -> bool:
    it = iter(hay)
    return all(c in it for c in needle)


def _score(word: str, model: Model) -> int | None:
    """How well one typed word fits: the model's ID or name first, then the provider's name, then loose letters."""
    slug, name, provider = _squash(model.id), _squash(model.name), _squash(NAMES[model.service] + model.service)
    if slug.startswith(word) or name.startswith(word):
        return 0
    if word in slug or word in name:
        return 1
    if word in provider:
        return 2
    if len(word) > 2 and (_subsequence(word, slug) or _subsequence(word, name)):
        return 3
    return None


def search(query: str, listed: list[Model]) -> list[int]:
    """The indexes of the models matching *query*: every word must match the model or its provider ("go glm",
    "chatgpt sol", "kimi3"). Grouped by provider, the better matches first inside each."""
    words = [w for w in (_squash(part) for part in query.replace("/", " ").split()) if w]
    order = {service: i for i, service in enumerate(NAMES)}
    ranked = []
    for index, model in enumerate(listed):
        scores = [_score(word, model) for word in words]
        if None not in scores:
            ranked.append((order[model.service], sum(scores), index))  # type: ignore[arg-type]
    return [index for _, _, index in sorted(ranked)]
