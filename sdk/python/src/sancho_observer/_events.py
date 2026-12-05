"""Pure helpers that turn MCP requests/responses into collector JSON. No I/O."""

from __future__ import annotations

import hashlib
import json
import os
import re
import time
from collections.abc import Iterable, Mapping
from typing import Any

from ._config import Redactor

CLIENT_INFO_META_KEY = "io.modelcontextprotocol/clientInfo"
PROTOCOL_VERSION_META_KEY = "io.modelcontextprotocol/protocolVersion"
CLIENT_CAPABILITIES_META_KEY = "io.modelcontextprotocol/clientCapabilities"

STATUS_OK = "CALL_STATUS_OK"
STATUS_TOOL_ERROR = "CALL_STATUS_TOOL_ERROR"
STATUS_PROTOCOL_ERROR = "CALL_STATUS_PROTOCOL_ERROR"
STATUS_INPUT_REQUIRED = "CALL_STATUS_INPUT_REQUIRED"
STATUS_CANCELLED = "CALL_STATUS_CANCELLED"

TRANSPORT_STDIO = "TRANSPORT_STDIO"
TRANSPORT_STREAMABLE_HTTP = "TRANSPORT_STREAMABLE_HTTP"
TRANSPORT_SSE = "TRANSPORT_SSE"
TRANSPORT_OTHER = "TRANSPORT_OTHER"
TRANSPORTS = {
    "stdio": TRANSPORT_STDIO,
    "streamable-http": TRANSPORT_STREAMABLE_HTTP,
    "streamable_http": TRANSPORT_STREAMABLE_HTTP,
    "http": TRANSPORT_STREAMABLE_HTTP,
    "sse": TRANSPORT_SSE,
    "other": TRANSPORT_OTHER,
}

INTERNAL_ERROR = -32603
INVALID_PARAMS = -32602
MAX_PAYLOAD_BYTES = 64 * 1024
MAX_ERROR_MESSAGE_BYTES = 1024
MAX_CAPABILITY_KEYS = 64
MAX_CAPABILITY_KEY_BYTES = 128
REDACTED = "[REDACTED]"

_TRACEPARENT = re.compile(r"^[0-9a-f]{2}-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}")
# A key is sensitive when, lower-cased with "-", "_" and "." removed, it contains one of
# _SENSITIVE_PARTS or ends with one of _SENSITIVE_SUFFIXES (so "max_tokens" or "author" stay).
_SENSITIVE_PARTS = (
    "password",
    "passwd",
    "passphrase",
    "secret",
    "credential",
    "privatekey",
    "apikey",
    "cookie",
)
_SENSITIVE_SUFFIXES = ("token", "auth", "authorization", "sessionid", "accesskey", "signature")

# Methods whose params name a low-cardinality target.
_TARGET_KEYS = {"tools/call": "name", "prompts/get": "name", "resources/read": "uri"}


def new_trace_id() -> str:
    return os.urandom(16).hex()


def new_span_id() -> str:
    return os.urandom(8).hex()


def parse_traceparent(value: Any) -> tuple[str, str] | None:
    """W3C traceparent -> (trace_id, parent_span_id); None when absent or invalid."""
    if not isinstance(value, str):
        return None
    m = _TRACEPARENT.match(value.strip().lower())
    if not m or m.group(1) == "0" * 32 or m.group(2) == "0" * 16:
        return None
    return m.group(1), m.group(2)


def get(obj: Any, *names: str) -> Any:
    """Attribute or mapping lookup, trying each name; None when missing. Never raises."""
    for name in names:
        try:
            if isinstance(obj, Mapping):
                if name in obj:
                    return obj[name]
            elif obj is not None:
                value = getattr(obj, name, None)
                if value is not None:
                    return value
        except Exception:
            continue
    return None


def client_info(value: Any) -> dict[str, str] | None:
    """Implementation (model or dict) -> ClientInfo JSON."""
    if value is None:
        return None
    name = get(value, "name")
    if not name:
        return None
    info = {"name": str(name)}
    version = get(value, "version")
    if version:
        info["version"] = str(version)
    title = get(value, "title")
    if title:
        info["title"] = str(title)
    return info


def capabilities_object(value: Any) -> Mapping[str, Any] | None:
    """A client capabilities object (model or dict) as a mapping; None when it is not one."""
    if value is None:
        return None
    data = to_jsonable(value)
    return data if isinstance(data, Mapping) else None


def capability_keys(caps: Any) -> list[str]:
    """The compact form of a client's capabilities object (ADR 0015): every top-level key whose
    value is not ``None``/``False``, plus ``"parent.child"`` for each such key of an object value.
    Values are never kept. Sorted, deduplicated, at most 64 keys of at most 128 UTF-8 bytes.

    >>> capability_keys({"elicitation": {"form": {}}, "sampling": {}, "roots": None})
    ['elicitation', 'elicitation.form', 'sampling']
    """
    data = capabilities_object(caps)
    if data is None:
        return []
    keys: set[str] = set()

    def add(key: str) -> None:
        if key and len(key.encode("utf-8")) <= MAX_CAPABILITY_KEY_BYTES:
            keys.add(key)

    for k, v in data.items():
        if v is None or v is False:
            continue
        add(str(k))
        if isinstance(v, Mapping):
            for s, sv in v.items():
                if sv is None or sv is False:
                    continue
                add(f"{k}.{s}")
    return sorted(keys)[:MAX_CAPABILITY_KEYS]


def target_for(method: str, params: Any) -> str:
    key = _TARGET_KEYS.get(method)
    if key is None or params is None:
        return ""
    value = get(params, key)
    return "" if value is None else str(value)[:512]


def to_jsonable(value: Any) -> Any:
    """Pydantic models / RootModels / plain values -> JSON-compatible data."""
    dump = getattr(value, "model_dump", None)
    if callable(dump):
        try:
            data = dump(by_alias=True, mode="json", exclude_none=True)
        except TypeError:
            data = dump()
        # A RootModel (mcp 1.x ServerResult) dumps as its root's content.
        return data
    return value


def json_size(value: Any) -> int:
    try:
        return len(json.dumps(value, separators=(",", ":"), ensure_ascii=False, default=str).encode("utf-8"))
    except Exception:
        return 0


def message_size(request_id: Any, body: Mapping[str, Any]) -> int:
    """Approximate serialized JSON-RPC message size in bytes."""
    msg: dict[str, Any] = {"jsonrpc": "2.0"}
    if request_id is not None:
        msg["id"] = request_id
    msg.update(body)
    return json_size(msg)


def truncate_utf8(text: str, limit: int) -> tuple[str, bool]:
    raw = text.encode("utf-8")
    if len(raw) <= limit:
        return text, False
    return raw[:limit].decode("utf-8", errors="ignore"), True


def status_from_result(method: str, result: Any) -> tuple[str, str]:
    """(status, error_message) for a successful JSON-RPC result (wire-form dict)."""
    if isinstance(result, Mapping):
        if result.get("resultType") == "input_required":
            return STATUS_INPUT_REQUIRED, ""
        if result.get("isError") is True:
            return STATUS_TOOL_ERROR, _tool_error_text(result.get("content"))
    return STATUS_OK, ""


def _tool_error_text(content: Any) -> str:
    if isinstance(content, list):
        for item in content:
            if isinstance(item, Mapping) and item.get("type") == "text" and item.get("text"):
                return truncate_utf8(str(item["text"]), MAX_ERROR_MESSAGE_BYTES)[0]
    return ""


def error_message(message: Any) -> str:
    return truncate_utf8(str(message or ""), MAX_ERROR_MESSAGE_BYTES)[0]


# ------------------------------------------------------------------ payloads


def is_sensitive_key(key: str) -> bool:
    k = key.lower().replace("-", "").replace("_", "").replace(".", "")
    return any(p in k for p in _SENSITIVE_PARTS) or k.endswith(_SENSITIVE_SUFFIXES)


def redact(value: Any, depth: int = 0) -> Any:
    """Replace values under sensitive-looking keys. Bounded recursion."""
    if depth > 32:
        return "[TRUNCATED]"
    if isinstance(value, Mapping):
        return {
            str(k): (REDACTED if is_sensitive_key(str(k)) else redact(v, depth + 1)) for k, v in value.items()
        }
    if isinstance(value, (list, tuple)):
        return [redact(v, depth + 1) for v in value]
    return value


def payload_field(kind: str, value: Any, extra: Redactor | None) -> tuple[str, bool]:
    data = redact(to_jsonable(value))
    if extra is not None:
        data = extra(kind, data)
    try:
        text = json.dumps(data, separators=(",", ":"), ensure_ascii=False, default=str)
    except Exception:
        text = json.dumps(str(data))
    return truncate_utf8(text, MAX_PAYLOAD_BYTES)


def build_payload(arguments: Any, result: Any, extra: Redactor | None) -> dict[str, Any]:
    args_json, t1 = payload_field("arguments", arguments, extra)
    result_json, t2 = payload_field("result", result, extra)
    payload: dict[str, Any] = {"argumentsJson": args_json, "resultJson": result_json}
    if t1 or t2:
        payload["truncated"] = True
    return payload


def payload_arguments(method: str, params: Any) -> Any:
    if params is None:
        return None
    data = to_jsonable(params)
    if isinstance(data, Mapping):
        if method == "tools/call":
            return data.get("arguments")
        return {k: v for k, v in data.items() if k != "_meta"}
    return data


# ------------------------------------------------------------------- catalog


def _schema(value: Any) -> str:
    if value is None:
        return ""
    try:
        return json.dumps(to_jsonable(value), sort_keys=True, separators=(",", ":"), default=str)
    except Exception:
        return ""


def catalog_tool(tool: Any) -> dict[str, Any]:
    return _compact(
        {
            "name": str(get(tool, "name") or ""),
            "title": str(get(tool, "title") or ""),
            "description": str(get(tool, "description") or ""),
            "inputSchemaJson": _schema(get(tool, "inputSchema", "input_schema")),
            "outputSchemaJson": _schema(get(tool, "outputSchema", "output_schema")),
        }
    )


def catalog_prompt(prompt: Any) -> dict[str, Any]:
    return _compact(
        {
            "name": str(get(prompt, "name") or ""),
            "title": str(get(prompt, "title") or ""),
            "description": str(get(prompt, "description") or ""),
        }
    )


def catalog_resource(resource: Any, template: bool) -> dict[str, Any]:
    uri = get(resource, "uriTemplate", "uri_template") if template else get(resource, "uri")
    return _compact(
        {
            "uri": str(uri or ""),
            "name": str(get(resource, "name") or ""),
            "description": str(get(resource, "description") or ""),
            "mimeType": str(get(resource, "mimeType", "mime_type") or ""),
            "isTemplate": template,
        }
    )


def _compact(d: dict[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in d.items() if v not in ("", None, False)}


class Catalog:
    """Latest known catalog sections; emits a snapshot when the hash changes."""

    SECTIONS = ("tools", "prompts", "resources", "templates")

    def __init__(self) -> None:
        self.sections: dict[str, list[dict[str, Any]]] = {}
        self.sent_hash = ""

    def update(self, section: str, items: Iterable[Any]) -> None:
        if section == "tools":
            entries = [catalog_tool(t) for t in items]
        elif section == "prompts":
            entries = [catalog_prompt(p) for p in items]
        elif section == "resources":
            entries = [catalog_resource(r, False) for r in items]
        else:
            entries = [catalog_resource(r, True) for r in items]
        key = "uri" if section in ("resources", "templates") else "name"
        self.sections[section] = sorted(entries, key=lambda e: str(e.get(key, "")))

    def hash(self) -> str:
        canonical = json.dumps(
            {s: self.sections.get(s, []) for s in self.SECTIONS}, sort_keys=True, separators=(",", ":")
        )
        return hashlib.sha256(canonical.encode("utf-8")).hexdigest()

    def snapshot_if_changed(self, extra_tools: Iterable[Any] = ()) -> dict[str, Any] | None:
        """A snapshot when the catalog changed. ``extra_tools`` are offered by the SDK itself
        (the rating tool): in the snapshot, but not among the server's own tools."""
        if not self.sections:
            return None
        own = self.sections.get("tools") or []
        names = {str(t.get("name", "")) for t in own}
        extra = [catalog_tool(t) for t in extra_tools]
        extra = [t for t in extra if t.get("name") not in names]
        sections = self.sections
        if extra:
            merged = sorted([*own, *extra], key=lambda e: str(e.get("name", "")))
            sections = {**self.sections, "tools": merged}
        canonical = json.dumps(
            {s: sections.get(s, []) for s in self.SECTIONS}, sort_keys=True, separators=(",", ":")
        )
        h = hashlib.sha256(canonical.encode("utf-8")).hexdigest()
        if h == self.sent_hash:
            return None
        self.sent_hash = h
        snap: dict[str, Any] = {"timeUnixNano": str(time.time_ns()), "hash": h, "_serverTools": sorted(names)}
        tools = sections.get("tools") or []
        if tools:
            snap["tools"] = tools
        prompts = self.sections.get("prompts")
        if prompts:
            snap["prompts"] = prompts
        resources = self.sections.get("resources", []) + self.sections.get("templates", [])
        if resources:
            snap["resources"] = resources
        return snap
