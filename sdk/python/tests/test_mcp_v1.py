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
