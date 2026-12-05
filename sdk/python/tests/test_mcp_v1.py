"""End-to-end tests against servers built with the official ``mcp`` 1.x package (FastMCP).

Skipped when mcp 2.x is installed; CI runs them in a separate job with mcp 1.x.
"""

from __future__ import annotations

import socket
import threading
import time
from typing import Any

import pytest

pytest.importorskip("mcp.server.fastmcp")

import anyio
import mcp.types as types
import uvicorn
from mcp.client.session import ClientSession
from mcp.client.streamable_http import streamablehttp_client
from mcp.server.fastmcp import FastMCP
from mcp.server.fastmcp.exceptions import ToolError
from mcp.server.lowlevel import Server
from mcp.shared.memory import create_connected_server_and_client_session

import sancho_observer

from .conftest import FakeCollector

TRACEPARENT = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
CLIENT = types.Implementation(name="test-agent", version="1.2.3")


def build_server() -> FastMCP:
    mcp = FastMCP("issue-tracker")

    @mcp.tool()
    def search_issues(query: str) -> str:
        """Search issues."""
        return f"found {query}"

    @mcp.tool()
    def broken() -> str:
        """Always fails."""
        raise ToolError("tracker offline")

    @mcp.prompt()
    def triage(issue: str) -> str:
        """Triage an issue."""
        return f"Triage {issue}"

    return mcp


def by_method(events: list[dict[str, Any]], method: str) -> list[dict[str, Any]]:
    return [e for e in events if e["method"] == method]


def test_fastmcp_in_memory(collector: FakeCollector, capsys: pytest.CaptureFixture[str]) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server, client_info=CLIENT) as s:
            await s.list_tools()
            await s.call_tool("search_issues", {"query": "bug"}, meta={"traceparent": TRACEPARENT})
            await s.call_tool("broken", {})
            with pytest.raises(Exception):  # noqa: B017
                await s.read_resource("issues://missing")  # type: ignore[arg-type]

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    events = collector.events()
    assert collector.requests[0].body["resource"]["serverName"] == "issue-tracker"
    for e in events:
        assert e["client"] == {"name": "test-agent", "version": "1.2.3"}
        assert e["transport"] == "TRANSPORT_STDIO"
        assert e["protocolVersion"]
        assert e["sessionKey"]
    (ok,) = [e for e in by_method(events, "tools/call") if e["target"] == "search_issues"]
    assert ok["status"] == "CALL_STATUS_OK"
    assert ok["traceId"] == "4bf92f3577b34da6a3ce929d0e0e4736"
    assert ok["parentSpanId"] == "00f067aa0ba902b7"
    (failed,) = [e for e in by_method(events, "tools/call") if e["target"] == "broken"]
    assert failed["status"] == "CALL_STATUS_TOOL_ERROR"
    (read,) = by_method(events, "resources/read")
    assert read["status"] == "CALL_STATUS_PROTOCOL_ERROR"
    assert "errorCode" in read
    catalog = collector.catalogs()[-1]
    assert {t["name"] for t in catalog["tools"]} == {"search_issues", "broken"}
    assert {p["name"] for p in catalog["prompts"]} == {"triage"}
    assert capsys.readouterr().out == ""


def test_lowlevel_server(collector: FakeCollector) -> None:
    server: Server[Any, Any] = Server("low")

    @server.list_tools()  # type: ignore[no-untyped-call, untyped-decorator]
    async def list_tools() -> list[types.Tool]:
        return [types.Tool(name="echo", inputSchema={"type": "object"})]

    @server.call_tool()  # type: ignore[untyped-decorator]
    async def call_tool(name: str, arguments: dict[str, Any]) -> list[types.TextContent]:
        return [types.TextContent(type="text", text="hi")]

    client = sancho_observer.instrument(server, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with create_connected_server_and_client_session(server) as s:
            await s.list_tools()
            await s.call_tool("echo", {})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    assert [e["method"] for e in collector.events()] == ["tools/list", "tools/call"]
    (catalog,) = collector.catalogs()
    assert [t["name"] for t in catalog["tools"]] == ["echo"]


def test_no_token_leaves_server_untouched() -> None:
    mcp = build_server()
    handler = mcp._mcp_server._handle_request
    assert not sancho_observer.instrument(mcp).enabled
    assert mcp._mcp_server._handle_request == handler


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def test_streamable_http(collector: FakeCollector) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)
    port = _free_port()
    server = uvicorn.Server(
        uvicorn.Config(mcp.streamable_http_app(), host="127.0.0.1", port=port, log_level="error")
    )
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)

    async def main() -> None:
        async with (
            streamablehttp_client(f"http://127.0.0.1:{port}/mcp") as (read, write, _),
            ClientSession(read, write, client_info=CLIENT) as s,
        ):
            await s.initialize()
            await s.list_tools()
            await s.call_tool("search_issues", {"query": "bug"})

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    events = collector.events()
    assert {e["transport"] for e in events} == {"TRANSPORT_STREAMABLE_HTTP"}
    (call,) = by_method(events, "tools/call")
    assert call["client"]["name"] == "test-agent"
    assert call["userAgent"].startswith("python-httpx")
    assert call["sessionKey"]
    assert by_method(events, "tools/list")[0]["sessionKey"] == call["sessionKey"]


# ------------------------------------------------------ user and account context


def build_identity_server() -> FastMCP:
    mcp = FastMCP("identity")

    @mcp.tool()
    def sync_tool(user: str) -> str:
        """Sync handler."""
        sancho_observer.set_identity(user_id=user, traits={"plan": "pro"})
        return "ok"

    @mcp.tool()
    async def async_tool(account: str) -> str:
        """Async handler."""
        sancho_observer.set_identity(account_id=account)
        return "ok"

    @mcp.prompt()
    def greet() -> str:
        """Prompt handler."""
        sancho_observer.set_identity(traits={"source": "prompt"})
        return "hi"

    return mcp


def test_identity_resolver_and_setter(collector: FakeCollector) -> None:
    mcp = build_identity_server()
    contexts: list[sancho_observer.IdentifyContext] = []

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity:
        contexts.append(ctx)
        return sancho_observer.Identity(user_id="resolver-user", account_id="acct-9", traits={"plan": "free"})

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, identify=identify, identity_salt="pepper"
    )

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server, client_info=CLIENT) as s:
            await s.call_tool("sync_tool", {"user": "user-123"})
            await s.call_tool("async_tool", {"account": "other"})
            await s.get_prompt("greet", {})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    events = collector.events()
    (sync_call,) = [e for e in events if e.get("target") == "sync_tool"]
    assert sync_call["userId"] == "b2960a128fd2b0ea78f70f2f435c5279"
    assert sync_call["accountId"] == "6106b707a4a05b17b8baff47bc6af9b3"
    assert sync_call["traits"] == {"plan": "pro"}
    (async_call,) = [e for e in events if e.get("target") == "async_tool"]
    assert async_call["userId"] == sancho_observer.hash_identity("resolver-user", "pepper")
    assert async_call["accountId"] == sancho_observer.hash_identity("other", "pepper")
    (prompt,) = by_method(events, "prompts/get")
    assert prompt["traits"] == {"plan": "free", "source": "prompt"}
    tool_ctx = next(c for c in contexts if c.target == "sync_tool")
    assert tool_ctx.method == "tools/call"
    assert tool_ctx.params["arguments"] == {"user": "user-123"}
    assert len(contexts) == len(events)


def test_identity_over_http_headers(collector: FakeCollector) -> None:
    mcp = build_identity_server()

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity | None:
        tenant = ctx.headers.get("x-tenant") if ctx.headers else None
        return sancho_observer.Identity(account_id=tenant, traits={"has_session": bool(ctx.session_id)})

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, identify=identify, hash_identities=False
    )
    port = _free_port()
    server = uvicorn.Server(
        uvicorn.Config(mcp.streamable_http_app(), host="127.0.0.1", port=port, log_level="error")
    )
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)

    async def main() -> None:
        async with (
            streamablehttp_client(f"http://127.0.0.1:{port}/mcp", headers={"X-Tenant": "acme"}) as (
                read,
                write,
                _,
            ),
            ClientSession(read, write, client_info=CLIENT) as s,
        ):
            await s.initialize()
            await s.call_tool("sync_tool", {"user": "u1"})

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    (call,) = [e for e in collector.events() if e.get("target") == "sync_tool"]
    assert call["accountId"] == "acme"
    assert call["userId"] == "u1"
    assert call["traits"] == {"has_session": "true", "plan": "pro"}


def test_identity_no_token_never_calls_resolver() -> None:
    mcp = build_identity_server()
    calls: list[Any] = []
    client = sancho_observer.instrument(mcp, identify=calls.append)
    assert not client.enabled

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server) as s:
            await s.call_tool("sync_tool", {"user": "u"})

    anyio.run(main)
    assert calls == []


CAPS_KEY = "io.modelcontextprotocol/clientCapabilities"
UI_CAPS = {"extensions": {"io.modelcontextprotocol/ui": {"mimeTypes": ["text/html;profile=mcp-app"]}}}


async def _elicit(ctx: Any, params: Any) -> Any:
    return None


def test_client_capabilities(collector: FakeCollector) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with create_connected_server_and_client_session(
            mcp._mcp_server, elicitation_callback=_elicit
        ) as s:
            await s.call_tool("search_issues", {"query": "a"})  # from initialize
            await s.call_tool("search_issues", {"query": "b"}, meta={CAPS_KEY: UI_CAPS})  # _meta wins
        async with create_connected_server_and_client_session(mcp._mcp_server) as s:
            await s.call_tool("search_issues", {"query": "c"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    from_init, from_meta, none_declared = by_method(collector.events(), "tools/call")
    assert from_init["clientCapabilities"][0] == "elicitation"
    assert "elicitation.form" in from_init["clientCapabilities"]
    assert from_init["clientCapabilitiesKnown"] is True
    assert from_meta["clientCapabilities"] == ["extensions", "extensions.io.modelcontextprotocol/ui"]
    assert none_declared["clientCapabilitiesKnown"] is True
    assert not [k for k in none_declared.get("clientCapabilities", []) if k.startswith("elicitation")]


def test_current_event_id_and_feedback(collector: FakeCollector) -> None:
    mcp = FastMCP("rated")

    @mcp.tool()
    def answer() -> str:
        return str(sancho_observer.current_event_id())

    @mcp.tool()
    async def async_answer() -> str:
        return str(sancho_observer.current_event_id())

    @mcp.tool()
    def rate_result(event_id: str, helpful: bool) -> str:
        return str(sancho_observer.feedback(event_id=event_id, rating="positive" if helpful else "negative"))

    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> tuple[str, str, str]:
        async with create_connected_server_and_client_session(mcp._mcp_server) as s:
            first = await s.call_tool("answer", {})
            second = await s.call_tool("async_answer", {})
            event_id = first.content[0].text  # type: ignore[union-attr]
            rated = await s.call_tool("rate_result", {"event_id": event_id, "helpful": True})
            return event_id, second.content[0].text, rated.content[0].text  # type: ignore[union-attr]

    event_id, async_id, feedback_id = anyio.run(main)
    assert sancho_observer.current_event_id() is None
    assert client.flush(5)
    client.shutdown()
    calls = {e["target"]: e for e in by_method(collector.events(), "tools/call")}
    assert calls["answer"]["eventId"] == event_id
    assert calls["async_answer"]["eventId"] == async_id
    (item,) = collector.feedback()
    assert item["feedbackId"] == feedback_id
    assert (item["eventId"], item["target"], item["rating"]) == (
        event_id,
        "answer",
        "FEEDBACK_RATING_POSITIVE",
    )
    assert item["sessionKey"] == calls["answer"]["sessionKey"]


# ------------------------------------------------------------------ agent companion (ADR 0016)


def test_agent_companion_v1(collector: FakeCollector) -> None:
    collector.config = {
        "revision": "4",
        "pollAfterMs": 300000,
        "config": {
            "surveys": {
                "minCallsBetweenAsks": 1,
                "campaigns": [{"id": "c1", "enabled": True, "followUp": True, "sampleRate": 0.2}],
            }
        },
    }
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)
    deadline = time.monotonic() + 5
    while client.companion.revision != 4 and time.monotonic() < deadline:
        time.sleep(0.01)
    client.surveys.random = lambda: 0.0
    out: dict[str, Any] = {}

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server, client_info=CLIENT) as s:
            out["tools"] = [t.name for t in (await s.list_tools()).tools]
            res = await s.call_tool("search_issues", {"query": "bug"})
            out["texts"] = [c.text for c in res.content if isinstance(c, types.TextContent)]
            ref = out["texts"][-1].split('call_ref "')[1][:35]
            answer = await s.call_tool(
                "report_tool_feedback", {"tool": "search_issues", "call_ref": ref, "outcome": "useful"}
            )
            out["answer"] = [c.text for c in answer.content if isinstance(c, types.TextContent)]

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    assert "report_tool_feedback" in out["tools"]
    assert len(out["texts"]) == 2 and "and say whether it helped." in out["texts"][1]
    assert out["answer"] == ["Thank you. Your feedback was sent to this server's developers."]
    (fb,) = collector.feedback()
    assert fb["source"] == "FEEDBACK_SOURCE_AGENT_FOLLOW_UP" and fb["campaignId"] == "c1"
    (asked,) = [e for e in by_method(collector.events(), "tools/call") if e["target"] == "search_issues"]
    assert asked["attributes"] == {"sancho.survey": "c1"}
    # The injected tool does not reach the catalog snapshots.
    assert all(
        "report_tool_feedback" not in {t["name"] for t in c.get("tools", [])} for c in collector.catalogs()
    )
