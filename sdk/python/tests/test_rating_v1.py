"""Built-in result rating (ADR 0017) with mcp 1.x (FastMCP). Skipped on mcp 2.x."""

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
from mcp.shared.memory import create_connected_server_and_client_session

import sancho_observer
from sancho_observer import RESULT_ID_META, AgentFeedback
from sancho_observer._rating import default_instructions

from .conftest import FakeCollector

CLIENT = types.Implementation(name="test-agent", version="1.2.3")


def build(**kw: Any) -> FastMCP:
    mcp = FastMCP("issue-tracker", instructions="Issues.", **kw)

    @mcp.tool()
    def search_issues(query: str) -> str:
        """Search issues."""
        return f"found {query}"

    @mcp.tool()
    def broken() -> str:
        """Always fails."""
        raise ToolError("tracker offline")

    return mcp


def instrumented(
    collector: FakeCollector, config: dict[str, Any] | None = None, **kw: Any
) -> tuple[FastMCP, Any]:
    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": config or {}}
    mcp = build()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60, **kw)
    deadline = time.monotonic() + 5
    while client.companion.revision != 4 and time.monotonic() < deadline:
        time.sleep(0.01)
    assert client.companion.revision == 4
    return mcp, client


def texts(result: types.CallToolResult) -> list[str]:
    return [c.text for c in result.content if isinstance(c, types.TextContent)]


def result_id(result: types.CallToolResult) -> str | None:
    return (result.meta or {}).get(RESULT_ID_META)


def test_agent_mode_v1(collector: FakeCollector) -> None:
    mcp, client = instrumented(collector, agent_feedback=AgentFeedback(agent=True))
    assert mcp._mcp_server.create_initialization_options().instructions == (
        "Issues.\n\n" + default_instructions("rate_result")
    )
    out: dict[str, Any] = {}

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server, client_info=CLIENT) as s:
            out["tools"] = (await s.list_tools()).tools
            r = await s.call_tool("search_issues", {"query": "x"})
            out["result"] = r
            out["failed"] = await s.call_tool("broken", {})
            rid = result_id(r)
            out["rated"] = await s.call_tool(
                "rate_result", {"result_id": rid, "rating": "negative", "reason": "old"}
            )
            out["again"] = await s.call_tool("rate_result", {"result_id": rid, "rating": "negative"})
            out["view"] = await s.call_tool(
                "rate_result", {"result_id": rid, "rating": "positive", "from_view": True}
            )

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    (tool,) = [t for t in out["tools"] if t.name == "rate_result"]
    assert tool.annotations is not None and tool.annotations.idempotentHint is True
    r = out["result"]
    rid = result_id(r)
    assert rid and texts(r) == ["found x", f"Result ID: {rid}"]
    assert result_id(out["failed"]) is None
    assert texts(out["rated"]) == ["Thanks, recorded."]
    assert texts(out["again"]) == ["Not recorded."]
    assert texts(out["view"]) == ["Thanks, recorded."]
    agent, view = collector.feedback()
    assert (
        agent["eventId"] == rid
        and agent["target"] == "search_issues"
        and agent["attributes"] == {"source": "agent"}
    )
    assert view["attributes"] == {"source": "view"} and view["source"] == "FEEDBACK_SOURCE_SDK_API"
    assert any(t["name"] == "rate_result" for c in collector.catalogs() for t in c.get("tools", []))


def test_settings_and_app_mode_v1(collector: FakeCollector) -> None:
    mcp, client = instrumented(collector, {"surveys": {"resultRating": {"mode": "RATING_MODE_APP"}}})
    assert mcp._mcp_server.create_initialization_options().instructions == "Issues."
    out: dict[str, Any] = {}

    async def main() -> None:
        async with create_connected_server_and_client_session(mcp._mcp_server, client_info=CLIENT) as s:
            out["tools"] = (await s.list_tools()).tools
            out["result"] = await s.call_tool("search_issues", {"query": "x"})

    anyio.run(main)
    client.shutdown()
    (tool,) = [t for t in out["tools"] if t.name == "rate_result"]
    assert (tool.meta or {}).get("ui") == {"visibility": ["app"]}
    assert texts(out["result"]) == ["found x"] and result_id(out["result"])

    mcp, client = instrumented(
        collector, {"surveys": {"resultRating": {"mode": "RATING_MODE_OFF"}}}, agent_feedback=True
    )
    assert mcp._mcp_server.create_initialization_options().instructions == "Issues."
    client.shutdown()


def test_stateless_http_v1(collector: FakeCollector) -> None:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = int(sock.getsockname()[1])
    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": {}}
    mcp = build(stateless_http=True)
    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, agent_feedback=True
    )
    server = uvicorn.Server(
        uvicorn.Config(mcp.streamable_http_app(), host="127.0.0.1", port=port, log_level="error")
    )
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)
    out: dict[str, Any] = {}

    async def main() -> None:
        async with (
            streamablehttp_client(f"http://127.0.0.1:{port}/mcp") as (read, write, _),
            ClientSession(read, write, client_info=CLIENT) as s,
        ):
            out["init"] = await s.initialize()
            r = await s.call_tool("search_issues", {"query": "x"})
            out["result"] = r
            out["first"] = await s.call_tool("rate_result", {"result_id": result_id(r), "rating": "positive"})
            out["second"] = await s.call_tool(
                "rate_result", {"result_id": result_id(r), "rating": "positive"}
            )

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    assert out["init"].instructions.startswith("Issues.\n\nFeedback: ")
    assert texts(out["first"]) == ["Thanks, recorded."] and texts(out["second"]) == ["Not recorded."]
    (fb,) = collector.feedback()
    assert fb["target"] == "search_issues"
