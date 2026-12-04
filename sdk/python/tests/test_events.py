from __future__ import annotations

import json

import pytest

from sancho_observer import _events as ev


def test_traceparent() -> None:
    tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
    assert ev.parse_traceparent(tp) == ("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
    assert ev.parse_traceparent(tp.upper()) == ("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
    assert ev.parse_traceparent("00-" + "0" * 32 + "-00f067aa0ba902b7-01") is None
    assert ev.parse_traceparent("garbage") is None
    assert ev.parse_traceparent(None) is None
    assert len(ev.new_trace_id()) == 32
    assert len(ev.new_span_id()) == 16


def test_status_mapping() -> None:
    assert ev.status_from_result("tools/call", {"content": []}) == (ev.STATUS_OK, "")
    assert ev.status_from_result(
        "tools/call", {"isError": True, "content": [{"type": "text", "text": "boom"}]}
    ) == (
        ev.STATUS_TOOL_ERROR,
        "boom",
    )
    assert (
        ev.status_from_result("tools/call", {"resultType": "input_required"})[0] == ev.STATUS_INPUT_REQUIRED
    )
    assert ev.status_from_result("tools/call", {"resultType": "complete"})[0] == ev.STATUS_OK


def test_target() -> None:
    assert ev.target_for("tools/call", {"name": "search"}) == "search"
    assert ev.target_for("prompts/get", {"name": "p"}) == "p"
    assert ev.target_for("resources/read", {"uri": "file:///x"}) == "file:///x"
    assert ev.target_for("tools/list", {"cursor": "c"}) == ""


def test_client_info() -> None:
    assert ev.client_info({"name": "claude-code", "version": "2.3.1"}) == {
        "name": "claude-code",
        "version": "2.3.1",
    }
    assert ev.client_info({"version": "1"}) is None
    assert ev.client_info(None) is None


def test_redaction_and_truncation() -> None:
    args = {
        "query": "ok",
        "api_key": "sk-123",
        "nested": {"Authorization": "Bearer x", "password": "p", "list": [{"token": "t", "keep": 1}]},
    }
    payload = ev.build_payload(args, {"content": [{"type": "text", "text": "x" * 70_000}]}, None)
    data = json.loads(payload["argumentsJson"])
    assert data["query"] == "ok"
    assert data["api_key"] == ev.REDACTED
    assert data["nested"]["Authorization"] == ev.REDACTED
    assert data["nested"]["password"] == ev.REDACTED
    assert data["nested"]["list"] == [{"token": ev.REDACTED, "keep": 1}]
    assert len(payload["resultJson"].encode()) == ev.MAX_PAYLOAD_BYTES
    assert payload["truncated"] is True


def test_sensitive_keys() -> None:
    for key in ("password", "API-Key", "client_secret", "access_token", "Authorization", "x-auth", "Cookie"):
        assert ev.is_sensitive_key(key), key
    for key in ("max_tokens", "author", "query", "tokens_used"):
        assert not ev.is_sensitive_key(key), key


def test_custom_redactor() -> None:
    payload = ev.build_payload(
        {"email": "a@b.c"}, None, lambda kind, v: "[hidden]" if kind == "arguments" else v
    )
    assert payload["argumentsJson"] == '"[hidden]"'
    assert payload["resultJson"] == "null"
    assert "truncated" not in payload


def test_truncate_utf8_keeps_valid_text() -> None:
    text, cut = ev.truncate_utf8("é" * 10, 5)
    assert cut and text == "éé"


def test_catalog_hash_is_stable_and_detects_changes() -> None:
    tools = [
        {
            "name": "b",
            "description": "B",
            "inputSchema": {"type": "object", "properties": {"y": {}, "x": {}}},
        },
        {"name": "a", "inputSchema": {"type": "object"}},
    ]
    c1 = ev.Catalog()
    c1.update("tools", tools)
    c2 = ev.Catalog()
    c2.update("tools", list(reversed(tools)))
    assert c1.hash() == c2.hash()

    snap = c1.snapshot_if_changed()
    assert snap is not None
    assert [t["name"] for t in snap["tools"]] == ["a", "b"]
    assert c1.snapshot_if_changed() is None  # unchanged

    c1.update("templates", [{"uriTemplate": "file:///{path}", "name": "files"}])
    snap = c1.snapshot_if_changed()
    assert snap is not None
    assert snap["resources"] == [{"uri": "file:///{path}", "name": "files", "isTemplate": True}]


def test_capability_keys() -> None:
    caps = {
        "elicitation": {"form": {}},
        "sampling": {},
        "extensions": {"io.modelcontextprotocol/ui": {"mimeTypes": ["text/html;profile=mcp-app"]}},
    }
    assert ev.capability_keys(caps) == [
        "elicitation",
        "elicitation.form",
        "extensions",
        "extensions.io.modelcontextprotocol/ui",
        "sampling",
    ]
    # null / false values are left out, at every level; values are never kept.
    assert ev.capability_keys({"roots": {"listChanged": False}, "tasks": None, "sampling": False}) == [
        "roots"
    ]
    assert ev.capability_keys({"roots": {"listChanged": True}}) == ["roots", "roots.listChanged"]
    assert ev.capability_keys({}) == []
    assert ev.capability_keys(None) == []
    assert ev.capability_keys(["not", "an", "object"]) == []


def test_capability_keys_bounds() -> None:
    many = {f"k{i:03d}": {} for i in range(100)}
    keys = ev.capability_keys(many)
    assert len(keys) == ev.MAX_CAPABILITY_KEYS
    assert keys == sorted(keys)
    long = "x" * 129
    assert ev.capability_keys({long: {}, "ok": {"y" * 200: {}}}) == ["ok"]
    assert ev.capability_keys({"x" * 128: {}}) == ["x" * 128]


def test_capability_keys_from_model() -> None:
    types = pytest.importorskip("mcp.types")
    caps = types.ClientCapabilities(sampling=types.SamplingCapability(), roots=None)
    assert ev.capability_keys(caps) == ["sampling"]
