"""User and account context (ADR 0012): what the server author attaches, normalized and hashed.

MCP carries no user identity, so nothing here is captured automatically: the SDK sends only
what the author returns from the ``identify`` resolver or passes to :func:`set_identity`.
"""

from __future__ import annotations

import contextvars
import hashlib
import hmac
import math
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any

MAX_ID_BYTES = 128
MAX_TRAITS = 8
MAX_TRAIT_KEY_BYTES = 64
MAX_TRAIT_VALUE_BYTES = 128
HASH_HEX_CHARS = 32


@dataclass(frozen=True)
class Identity:
    """The end user and customer account behind one request.

    ``user_id`` and ``account_id`` are hashed before they leave the process unless
    ``hash_identities=False``. ``traits`` are low-cardinality labels (``{"plan": "pro"}``),
    sent as-is: never put personal data in them.
    """

    user_id: str | None = None
    account_id: str | None = None
    traits: Mapping[str, Any] | None = None


@dataclass(frozen=True)
class IdentifyContext:
    """What the SDK knows about a request when it calls the ``identify`` resolver.

    ``auth_info`` is the MCP SDK's ``AccessToken`` (``client_id``, ``scopes``, ``subject``,
    ``claims``, ...) when the server uses the ``mcp`` package's OAuth support, else ``None``.
    ``request_context`` is the mcp 2.x ``ServerRequestContext`` handed to middleware (``None``
    on mcp 1.x); ``http_request`` is the Starlette request on HTTP transports.
    """

    method: str
    target: str
    params: Any
    headers: Mapping[str, str] | None
    session_id: str | None
    auth_info: Any = None
    request_context: Any = None
    http_request: Any = None


class _Slot:
    """Per-request holder that :func:`set_identity` writes into."""

    __slots__ = ("account_id", "closed", "traits", "user_id")

    def __init__(self) -> None:
        self.user_id: Any = None
        self.account_id: Any = None
        self.traits: dict[Any, Any] = {}
        self.closed = False


_current: contextvars.ContextVar[_Slot | None] = contextvars.ContextVar("sancho_identity", default=None)


def set_identity(
    user_id: str | None = None,
    account_id: str | None = None,
    traits: Mapping[str, Any] | None = None,
) -> None:
    """Attach user/account context to the MCP request currently being handled.

    Call it from a tool, prompt or resource handler. Each given field overrides the one
    returned by the ``identify`` resolver (``traits`` are merged, these win); ``None`` leaves
    a field unchanged. Outside an instrumented request, or when the SDK is disabled, it does
    nothing. Never raises.
    """
    try:
        slot = _current.get()
        if slot is None or slot.closed:
            return
        if user_id is not None:
            slot.user_id = user_id
        if account_id is not None:
            slot.account_id = account_id
        if traits is not None and isinstance(traits, Mapping):
            slot.traits.update(traits)
    except Exception:
        pass


def hash_identity(id: str, salt: str | None = None) -> str:
    """The pseudonymous form of a user or account id, as the SDK sends it.

    Lowercase hex of HMAC-SHA256(key=salt, message=id) when a salt is given, else of
    SHA-256(id); first 32 characters. The id is trimmed first. Identical across Sancho SDKs.
    """
    message = str(id).strip().encode("utf-8")
    if salt:
        digest = hmac.new(salt.encode("utf-8"), message, hashlib.sha256).hexdigest()
    else:
        digest = hashlib.sha256(message).hexdigest()
    return digest[:HASH_HEX_CHARS]


def _truncate(text: str, limit: int) -> str:
    raw = text.encode("utf-8")
    if len(raw) <= limit:
        return text
    return raw[:limit].decode("utf-8", errors="ignore")


def _scalar(value: Any) -> str | None:
    """Strings as-is; numbers and booleans as strings; anything else None."""
    if isinstance(value, str):
        return value
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        if not math.isfinite(value):
            return None
        if value.is_integer() and abs(value) < 1e21:
            return str(int(value))
        return repr(value)
    return None


def normalize_id(value: Any, hash_ids: bool, salt: str | None) -> str:
    """Trimmed (and hashed, or truncated to 128 bytes) id; "" when absent or empty."""
    text = _scalar(value) if not isinstance(value, bool) else None
    if text is None:
        return ""
    text = text.strip()
    if not text:
        return ""
    if hash_ids:
        return hash_identity(text, salt)
    return _truncate(text, MAX_ID_BYTES)


def normalize_traits(traits: Any) -> dict[str, str]:
    out: dict[str, str] = {}
    if not isinstance(traits, Mapping):
        return out
    for key, value in traits.items():
        if not isinstance(key, str) or not key.strip():
            continue
        text = _scalar(value)
        if not text:
            continue
        k = _truncate(key, MAX_TRAIT_KEY_BYTES)
        if not k:
            continue
        if k not in out and len(out) >= MAX_TRAITS:
            continue
        out[k] = _truncate(text, MAX_TRAIT_VALUE_BYTES)
    return out


def _field(obj: Any, *names: str) -> Any:
    for name in names:
        if isinstance(obj, Mapping):
            if obj.get(name) is not None:
                return obj[name]
        else:
            value = getattr(obj, name, None)
            if value is not None:
                return value
    return None


def wire_fields(resolved: Any, slot: _Slot | None, hash_ids: bool, salt: str | None) -> dict[str, Any]:
    """Merge resolver result and setter values into McpEvent JSON fields
    (``userId``, ``accountId``, ``traits``); empty values are omitted."""
    user_id = _field(resolved, "user_id", "userId") if resolved is not None else None
    account_id = _field(resolved, "account_id", "accountId") if resolved is not None else None
    # Setter traits win and come first, so they survive the 8-entry limit.
    traits: dict[Any, Any] = dict(slot.traits) if slot is not None else {}
    base_traits = _field(resolved, "traits") if resolved is not None else None
    if isinstance(base_traits, Mapping):
        for key, value in base_traits.items():
            traits.setdefault(key, value)
    if slot is not None:
        if slot.user_id is not None:
            user_id = slot.user_id
        if slot.account_id is not None:
            account_id = slot.account_id
    out: dict[str, Any] = {}
    uid = normalize_id(user_id, hash_ids, salt)
    if uid:
        out["userId"] = uid
    aid = normalize_id(account_id, hash_ids, salt)
    if aid:
        out["accountId"] = aid
    norm = normalize_traits(traits)
    if norm:
        out["traits"] = norm
    return out


def auth_info(http_request: Any) -> Any:
    """The MCP SDK's ``AccessToken`` for this request, if it authenticates with OAuth."""
    try:
        from mcp.server.auth.middleware.auth_context import get_access_token

        token = get_access_token()
        if token is not None:
            return token
    except Exception:
        pass
    try:
        scope = getattr(http_request, "scope", None)
        user = scope.get("user") if isinstance(scope, Mapping) else None
        return getattr(user, "access_token", None)
    except Exception:
        return None
