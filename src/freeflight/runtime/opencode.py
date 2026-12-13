"""OpenCode Go: one subscription key, many models, and each model says which API it is reached through.

Client rules (https://opencode.ai/docs/go/): send the key as a bearer token, name yourself in User-Agent, and send one
stable x-opencode-session per conversation so requests keep their route and prompt cache.

Standard library only, Python 3.9+, like the rest of the runtime.
"""
from __future__ import annotations

import json
import os
import time
import urllib.error
import uuid
from pathlib import Path
from typing import Any

try:                                   # imported as freeflight.runtime.opencode
    from . import auth as _auth
except ImportError:                    # run as a script (container mode)
    import auth as _auth  # noqa: E402

AUTH = "opencode"
KEY_ENV = "OPENCODE_API_KEY"
DEFAULT_BASE = "https://opencode.ai/inference/go"
DEFAULT_MODEL = "glm-5.3"
TTL_S = 3600
# The list's names for the APIs, and the transcript format and path this runtime uses for each. A model offered only
# through another one (Gemini) is reached through Chat Completions, which the service translates.
APIS = {"responses": ("openai-responses", "/openai/v1"), "chat-completions": ("openai-chat", "/openai/v1"),
        "messages": ("anthropic", "/anthropic")}
FALLBACK_API = "chat-completions"


def base() -> str:
    """The service's address. The variable exists for tests; a session's config.json cannot redirect the key."""
    return (os.environ.get("FREEFLIGHT_OPENCODE_BASE") or DEFAULT_BASE).rstrip("/")


def owns(api_base: Any) -> bool:
    """Whether *api_base* is the service itself, the only place its key is sent."""
    return str(api_base or "").rstrip("/").startswith(base() + "/")


def headers(session_id: str, user_agent: str) -> dict[str, str]:
    return {"x-opencode-session": str(uuid.UUID(session_id)), "User-Agent": user_agent}


def check_key(key: str, timeout: float = 15.0) -> str | None:
    """Why the service refuses *key*, or None. Raises OSError when it cannot be asked."""
    try:
        _auth.get_json(f"{base()}/v1/usage", key, timeout=timeout)
    except urllib.error.HTTPError as exc:
        if exc.code == 401:
            return "OpenCode Go does not know this key."
        if exc.code == 403:
            return "This key has no active OpenCode Go subscription."
        raise
    return None


def cache_path() -> Path:
    return _auth.home() / "opencode-models.json"


def _cached() -> dict[str, Any]:
    try:
        data = json.loads(cache_path().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) and data.get("base") == base() else {}


def _price(entry: Any) -> float | None:
    value = entry.get("price") if isinstance(entry, dict) else None
    return float(value) / 1e6 if isinstance(value, (int, float)) else None


def _parse(raw: dict[str, Any]) -> dict[str, Any] | None:
    """What the runtime needs of one list entry; None for decision and embedding models and ones without tools."""
    caps = raw.get("capabilities") or {}
    if raw.get("type") != "chat" or not (caps.get("tools") or {}).get("supported"):
        return None
    offered = raw.get("api") or {}
    api = raw.get("recommended_api")
    if api not in APIS:
        api = FALLBACK_API
    reasoning = caps.get("reasoning") or {}
    limit = raw.get("limit") or {}
    model: dict[str, Any] = {
        "name": str(raw.get("name") or raw.get("id")),
        "api": api,
        "efforts": [str(e) for e in reasoning.get("effort") or []],
        "context_window": limit.get("context"),
        "max_output_tokens": limit.get("output"),
        "reasoning_field": ((offered.get(api) or {}).get("compatibility") or {}).get("reasoning_field"),
        "input_modalities": (raw.get("modalities") or {}).get("input") or [],
    }
    cost = (raw.get("cost") or {}).get("text") or {}
    inp, out = _price(cost.get("input")), _price(cost.get("output"))
    if inp is not None and out is not None:
        cache = (cost.get("input") or {}).get("cache") or {}
        read = cache.get("read")
        model["pricing"] = {"input": inp, "output": out,
                            "cached_input": float(read) / 1e6 if isinstance(read, (int, float)) else inp}
    return model


def refresh(timeout: float = 15.0) -> dict[str, dict[str, Any]]:
    """Fetch the model list (it needs no key) and cache it in $FREEFLIGHT_HOME."""
    data = _auth.get_json(f"{base()}/v1/models", timeout=timeout)
    models = {}
    for raw in (data.get("data") if isinstance(data, dict) else None) or []:
        if isinstance(raw, dict) and raw.get("id"):
            parsed = _parse(raw)
            if parsed:
                models[str(raw["id"])] = parsed
    if not models:
        raise _auth.AuthError("OpenCode Go returned no usable models.")
    path = cache_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(f"{path.name}.{os.getpid()}.tmp")
    tmp.write_text(json.dumps({"base": base(), "fetched": time.time(), "models": models}), encoding="utf-8")
    os.replace(tmp, path)
    return models


def models(fresh: bool = False) -> dict[str, dict[str, Any]]:
    """The list, from the cache while it is recent; a stale cache still serves when the service cannot be reached."""
    cached = _cached()
    known = cached.get("models") or {}
    if known and not fresh and time.time() - float(cached.get("fetched") or 0) < TTL_S:
        return known
    try:
        return refresh()
    except (OSError, ValueError, _auth.AuthError):
        return known


def model(name: str) -> dict[str, Any]:
    """One model's entry, asking the service again for a name the cache does not know; {} when it is not listed."""
    found = (_cached().get("models") or {}).get(name)
    return found or models(fresh=not found).get(name) or {}


def route(name: str) -> dict[str, Any]:
    """The config a session needs to reach model *name*."""
    info = model(name)
    provider, path = APIS[info.get("api") or FALLBACK_API]
    out: dict[str, Any] = {"provider": provider, "api_base": base() + path, "auth": AUTH, "api_key_env": KEY_ENV,
                           "send_reasoning": True if info.get("reasoning_field") else "auto",
                           "pricing_per_token": info.get("pricing")}
    if info.get("context_window"):
        out["context_window"] = info["context_window"]
    return out
