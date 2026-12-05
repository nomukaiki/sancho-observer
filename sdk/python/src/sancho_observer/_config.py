"""Configuration: explicit options win over environment variables."""

from __future__ import annotations

import os
import sys
import threading
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from typing import Any

from ._identity import IdentifyContext, Identity
from ._rating import AgentFeedback, Rating, resolve_agent_feedback

_TRUE = {"1", "true", "yes", "on"}
_FALSE = {"0", "false", "no", "off"}

Redactor = Callable[[str, Any], Any]
"""Payload redaction hook: called with ``(kind, value)`` where kind is ``"arguments"`` or
``"result"``; returns the value to keep (already JSON-compatible)."""

Identify = Callable[[IdentifyContext], "Identity | Mapping[str, Any] | None"]
"""User/account resolver: called once per observed request; returns the request's identity."""


def _env(name: str) -> str | None:
    value = os.environ.get(name)
    if value is None:
        return None
    value = value.strip()
    return value or None


def _env_bool(name: str) -> bool | None:
    value = _env(name)
    if value is None:
        return None
    return value.lower() in _TRUE


@dataclass
class Options:
    """SDK options. Anything left as ``None`` falls back to the environment.

    =====================  ==========================  ===========================================
    Option                 Environment variable        Meaning
    =====================  ==========================  ===========================================
    ``token``              ``SANCHO_TOKEN``            Ingest token. Missing: the SDK is a no-op.
    ``endpoint``           ``SANCHO_ENDPOINT``         Collector base URL (required).
    ``server_name``        ``SANCHO_SERVER_NAME``      Overrides the MCP server's own name.
    ``server_version``     ``SANCHO_SERVER_VERSION``   Overrides the MCP server's own version.
    ``capture_payloads``   ``SANCHO_CAPTURE_PAYLOADS`` Record redacted arguments/results (off);
                                                       ``"remote"``: the Sancho settings decide.
    ``remote_config``      ``SANCHO_REMOTE_CONFIG``    Fetch the agent companion settings (on).
    ``surveys``            ``SANCHO_SURVEYS``          Allow agent surveys (on).
    ``debug``              ``SANCHO_DEBUG``            Diagnostic logs on stderr.
    ``identity_salt``      ``SANCHO_IDENTITY_SALT``    HMAC key for hashing user/account ids.
    =====================  ==========================  ===========================================
    """

    token: str | None = None
    endpoint: str | None = None
    server_name: str | None = None
    server_version: str | None = None
    #: ``True``/``False``, or ``"remote"`` to let the agent companion settings in Sancho decide.
    #: The settings can turn capture off (or down to arguments only) but never on when False.
    capture_payloads: bool | str | None = None
    debug: bool | None = None
    #: Fetch the agent companion settings from the collector (default ``True``).
    remote_config: bool | None = None
    #: Allow agent surveys: the feedback tool, follow-up asks and task debriefs, when they are
    #: switched on in Sancho (default ``True``). ``False`` is a code-level opt-out.
    surveys: bool | None = None
    #: Built-in result rating (ADR 0017) when the agent companion settings in Sancho do not
    #: set it: ``AgentFeedback(agent=True)`` (or ``True``, or ``SANCHO_AGENT_FEEDBACK=on``)
    #: offers a rating tool to the model, puts each result's id in its ``_meta`` and last
    #: line, and adds a paragraph to the server instructions. ``AgentFeedback(tool=True)``
    #: offers the tool to the server's own UI only.
    agent_feedback: AgentFeedback | bool | None = None
    #: Low-cardinality labels sent with every batch (deployment environment, region, ...).
    attributes: Mapping[str, str] = field(default_factory=dict)
    #: Extra redaction applied to captured payloads after the built-in key-based redaction.
    redact: Redactor | None = None
    #: Seconds between flushes.
    flush_interval: float = 2.0
    #: Flush as soon as this many events are queued.
    batch_size: int = 100
    #: Hard cap per Export request (the collector rejects more than 1000).
    max_batch_size: int = 1000
    #: Bounded in-memory queue; the oldest events are dropped when it is full.
    max_queue_size: int = 10_000
    #: Timeout for one Export HTTP request, seconds.
    request_timeout: float = 10.0
    #: Give up on a batch after this many failed attempts.
    max_attempts: int = 8
    #: Resolver for the user/account behind a request (see "User and account context").
    #: Called once per request; exceptions are swallowed (logged with ``debug``).
    identify: Identify | None = None
    #: Hash ``user_id`` / ``account_id`` before sending (default ``True``). Code-only opt-out.
    hash_identities: bool | None = None
    #: Secret, stable key for HMAC-SHA256 hashing of ids; recommended. Falls back to
    #: ``SANCHO_IDENTITY_SALT``; without one ids are hashed with plain SHA-256.
    identity_salt: str | None = None


@dataclass(frozen=True)
class Resolved:
    token: str | None
    endpoint: str | None
    server_name: str | None
    server_version: str | None
    capture_payloads: bool | str  # True, False or "remote"
    debug: bool
    attributes: Mapping[str, str]
    redact: Redactor | None
    flush_interval: float
    batch_size: int
    max_batch_size: int
    max_queue_size: int
    request_timeout: float
    max_attempts: int
    identify: Identify | None = None
    hash_identities: bool = True
    identity_salt: str | None = None
    remote_config: bool = True
    surveys: bool = True
    rating: Rating | None = None

    @property
    def enabled(self) -> bool:
        return bool(self.token and self.endpoint)


def resolve(options: Options | None) -> Resolved:
    o = options or Options()

    def pick(value: Any, env: Any) -> Any:
        return value if value is not None else env

    capture: bool | str
    raw_capture = o.capture_payloads if o.capture_payloads is not None else _env("SANCHO_CAPTURE_PAYLOADS")
    if isinstance(raw_capture, str):
        capture = (
            "remote" if raw_capture.strip().lower() == "remote" else raw_capture.strip().lower() in _TRUE
        )
    else:
        capture = bool(raw_capture)
    debug = pick(o.debug, _env_bool("SANCHO_DEBUG"))
    endpoint = pick(o.endpoint, _env("SANCHO_ENDPOINT"))
    if isinstance(endpoint, str):
        endpoint = endpoint.rstrip("/") or None
    return Resolved(
        token=pick(o.token, _env("SANCHO_TOKEN")) or None,
        endpoint=endpoint,
        server_name=pick(o.server_name, _env("SANCHO_SERVER_NAME")),
        server_version=pick(o.server_version, _env("SANCHO_SERVER_VERSION")),
        capture_payloads=capture,
        debug=bool(debug),
        attributes=dict(o.attributes),
        redact=o.redact,
        flush_interval=max(0.05, float(o.flush_interval)),
        batch_size=max(1, int(o.batch_size)),
        max_batch_size=max(1, min(1000, int(o.max_batch_size))),
        max_queue_size=max(1, int(o.max_queue_size)),
        request_timeout=max(0.1, float(o.request_timeout)),
        max_attempts=max(1, int(o.max_attempts)),
        identify=o.identify,
        hash_identities=o.hash_identities is not False,
        identity_salt=(o.identity_salt if o.identity_salt is not None else _env("SANCHO_IDENTITY_SALT"))
        or None,
        remote_config=o.remote_config
        if o.remote_config is not None
        else not _env_off("SANCHO_REMOTE_CONFIG"),
        surveys=o.surveys if o.surveys is not None else not _env_off("SANCHO_SURVEYS"),
        rating=resolve_agent_feedback(o.agent_feedback, _env("SANCHO_AGENT_FEEDBACK")),
    )


def _env_off(name: str) -> bool:
    value = _env(name)
    return value is not None and value.lower() in _FALSE


class Logger:
    """Writes to stderr only (stdout belongs to the stdio transport). Never raises."""

    def __init__(self, debug: bool) -> None:
        self.debug_enabled = debug
        self._once: set[str] = set()
        self._lock = threading.Lock()

    def _write(self, message: str) -> None:
        try:
            stream = sys.stderr
            if stream is not None:
                stream.write(f"[sancho] {message}\n")
                stream.flush()
        except Exception:
            pass

    def debug(self, message: str) -> None:
        if self.debug_enabled:
            self._write(message)

    def warn(self, message: str) -> None:
        self._write(message)

    def warn_once(self, key: str, message: str) -> None:
        with self._lock:
            if key in self._once:
                return
            self._once.add(key)
        self._write(message)
