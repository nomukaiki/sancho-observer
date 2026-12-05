"""Built-in result rating (ADR 0017) with mcp 2.x."""

from __future__ import annotations

import json
import os
import sys
import threading
import time
from pathlib import Path
from typing import Any

import pytest

pytest.importorskip("mcp.server.mcpserver")

import anyio
import uvicorn
from mcp import Client as McpClient
from mcp.server import Server
from mcp.server.mcpserver import MCPServer
from mcp.server.mcpserver.exceptions import ToolError
from mcp.types import CallToolResult, Implementation, ListToolsResult, TextContent, Tool

import sancho_observer
from sancho_observer import AgentFeedback
from sancho_observer._rating import RESULT_ID_META, default_instructions

from .conftest import FakeCollector

CLIENT = Implementation(name="test-agent", version="1.2.3")


def build(instructions: str | None = "Issues.") -> MCPServer:
    mcp = MCPServer("issue-tracker", version="1.4.0", instructions=instructions)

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
    collector: FakeCollector,
    config: dict[str, Any] | None = None,
    instructions: str | None = "Issues.",
    **kw: Any,
) -> tuple[MCPServer, sancho_observer.Client]:
    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": config or {}}
    mcp = build(instructions)
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60, **kw)
    deadline = time.monotonic() + 5
    while client.companion.revision != 4 and time.monotonic() < deadline:
        time.sleep(0.01)
    assert client.companion.revision == 4
    return mcp, client


def texts(result: CallToolResult) -> list[str]:
    return [c.text for c in result.content if isinstance(c, TextContent)]


def result_id(result: CallToolResult) -> str | None:
    return (result.meta or {}).get(RESULT_ID_META)


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_agent_mode(collector: FakeCollector, mode: str) -> None:
    mcp, client = instrumented(collector, agent_feedback=AgentFeedback(agent=True))
    out: dict[str, Any] = {}

    async def main() -> None:
        async with McpClient(mcp, mode=mode, client_info=CLIENT) as c:
            out["instructions"] = c.instructions
            out["tools"] = (await c.list_tools()).tools
            r = await c.call_tool("search_issues", {"query": "x"})
            out["result"] = r
            out["failed"] = await c.call_tool("broken", {})
            rid = result_id(r)
            out["rated"] = await c.call_tool(
                "rate_result", {"result_id": rid, "rating": "negative", "reason": "old"}
            )
            out["again"] = await c.call_tool("rate_result", {"result_id": rid, "rating": "positive"})
            out["view"] = await c.call_tool(
                "rate_result", {"result_id": rid, "rating": "positive", "from_view": True}
            )
            out["bad"] = await c.call_tool("rate_result", {"result_id": "nope", "rating": "positive"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    if mode == "legacy":  # the 2026-07-28 client does not read instructions without discover
        assert out["instructions"] == "Issues.\n\n" + default_instructions("rate_result")
    (tool,) = [t for t in out["tools"] if t.name == "rate_result"]
    assert tool.annotations.title == "Rate a result"
    assert tool.annotations.read_only_hint is False and tool.annotations.destructive_hint is False
    assert tool.annotations.idempotent_hint is True and tool.annotations.open_world_hint is False
    assert tool.input_schema["required"] == ["result_id", "rating"]
    assert not tool.meta
    r: CallToolResult = out["result"]
    rid = result_id(r)
    assert rid and texts(r) == ["found x", f"Result ID: {rid}"]
    assert result_id(out["failed"]) is None and not any("Result ID" in t for t in texts(out["failed"]))
    assert texts(out["rated"]) == ["Thanks, recorded."] and result_id(out["rated"]) is None
    assert texts(out["again"]) == ["Not recorded."]
    assert texts(out["view"]) == ["Thanks, recorded."]
    assert out["bad"].is_error
    agent, view = collector.feedback()
    assert agent["eventId"] == rid and agent["rating"] == "FEEDBACK_RATING_NEGATIVE"
    assert agent["reason"] == "old" and agent["target"] == "search_issues"
    assert agent["attributes"] == {"source": "agent"} and agent["source"] == "FEEDBACK_SOURCE_AGENT_TOOL"
    assert agent["client"] == {"name": "test-agent", "version": "1.2.3"}
    assert view["attributes"] == {"source": "view"} and view["source"] == "FEEDBACK_SOURCE_SDK_API"
    assert not [e for e in collector.events() if e.get("target") == "rate_result"]
    assert any(t["name"] == "rate_result" for c in collector.catalogs() for t in c.get("tools", []))


def test_options_and_app_mode(collector: FakeCollector) -> None:
    out: dict[str, Any] = {}

    async def run(mcp: MCPServer, key: str) -> None:
        async with McpClient(mcp, mode="legacy", client_info=CLIENT) as c:
            out[key] = (
                c.instructions,
                (await c.list_tools()).tools,
                await c.call_tool("search_issues", {"query": "x"}),
            )

    mcp, client = instrumented(
        collector, agent_feedback=AgentFeedback(agent=True, tool_name="rate", instructions="Rate things.")
    )
    anyio.run(run, mcp, "custom")
    client.shutdown()
    mcp, client = instrumented(
        collector, agent_feedback=AgentFeedback(agent=True, instructions=False, result_id_in_text=False)
    )
    anyio.run(run, mcp, "quiet")
    client.shutdown()
    mcp, client = instrumented(collector, agent_feedback=AgentFeedback(tool=True))
    anyio.run(run, mcp, "app")
    client.shutdown()

    instructions, tools, _ = out["custom"]
    assert instructions == "Issues.\n\nRate things." and any(t.name == "rate" for t in tools)
    instructions, _, r = out["quiet"]
    assert instructions == "Issues." and texts(r) == ["found x"] and result_id(r)
    instructions, tools, r = out["app"]
    assert instructions == "Issues." and texts(r) == ["found x"] and result_id(r)
    (tool,) = [t for t in tools if t.name == "rate_result"]
    assert tool.meta == {"ui": {"visibility": ["app"]}}


def test_off_by_default(collector: FakeCollector) -> None:
    mcp, client = instrumented(collector)
    plain = build()
    got: list[Any] = []

    async def main() -> None:
        for server in (mcp, plain):
            async with McpClient(server, mode="legacy", client_info=CLIENT) as c:
                tools = (await c.list_tools()).tools
                r = await c.call_tool("search_issues", {"query": "x"})
                got.append((c.instructions, [t.model_dump() for t in tools], r.model_dump()))

    anyio.run(main)
    client.shutdown()
    assert got[0] == got[1]


def test_lowlevel_server_and_name_clash(collector: FakeCollector) -> None:
    async def list_tools(ctx: Any, params: Any) -> ListToolsResult:
        return ListToolsResult(tools=[Tool(name="echo", input_schema={"type": "object"})])

    async def call_tool(ctx: Any, params: Any) -> CallToolResult:
        return CallToolResult(content=[TextContent(type="text", text="hi")])

    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": {}}
    server = Server(
        "low", version="0.0.1", instructions="Low.", on_list_tools=list_tools, on_call_tool=call_tool
    )
    client = sancho_observer.instrument(
        server, token="t", endpoint=collector.url, flush_interval=60, agent_feedback=True
    )
    out: dict[str, Any] = {}

    async def main() -> None:
        async with McpClient(server, mode="legacy", client_info=CLIENT) as c:
            out["instructions"] = c.instructions
            out["names"] = [t.name for t in (await c.list_tools()).tools]
            r = await c.call_tool("echo", {})
            out["result"] = r
            out["rated"] = await c.call_tool("rate_result", {"result_id": result_id(r), "rating": "positive"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    assert out["instructions"].startswith("Low.\n\nFeedback: ")
    assert out["names"] == ["echo", "rate_result"]
    assert texts(out["result"]) == ["hi", f"Result ID: {result_id(out['result'])}"]
    assert texts(out["rated"]) == ["Thanks, recorded."]
    assert collector.feedback()[0]["target"] == "echo"

    # A server tool of the same name wins; no IDs for a tool nobody can call.
    mcp, client = instrumented(collector, agent_feedback=True)

    @mcp.tool()
    def rate_result() -> str:
        """Mine."""
        return "mine"

    async def clash() -> None:
        async with McpClient(mcp, mode="legacy", client_info=CLIENT) as c:
            tools = [t for t in (await c.list_tools()).tools if t.name == "rate_result"]
            out["clash"] = (
                tools,
                await c.call_tool("rate_result", {}),
                await c.call_tool("search_issues", {"query": "x"}),
            )

    anyio.run(clash)
    client.shutdown()
    tools, own, r = out["clash"]
    assert len(tools) == 1 and tools[0].description == "Mine."
    assert texts(own) == ["mine"]
    assert texts(r) == ["found x"] and result_id(r) is None


def test_settings_switch_it(collector: FakeCollector) -> None:
    out: dict[str, Any] = {}

    async def run(mcp: MCPServer, key: str) -> None:
        async with McpClient(mcp, mode="legacy", client_info=CLIENT) as c:
            out[key] = (
                c.instructions,
                [t.name for t in (await c.list_tools()).tools],
                await c.call_tool("search_issues", {"query": "x"}),
            )

    mcp, client = instrumented(
        collector, {"surveys": {"resultRating": {"mode": "RATING_MODE_AGENT", "toolName": "rate_answer"}}}
    )
    anyio.run(run, mcp, "on")
    client.shutdown()
    mcp, client = instrumented(
        collector, {"surveys": {"resultRating": {"mode": "RATING_MODE_OFF"}}}, agent_feedback=True
    )
    anyio.run(run, mcp, "off")
    client.shutdown()
    mcp, client = instrumented(
        collector, {"surveys": {"resultRating": {"mode": "RATING_MODE_APP"}}}, surveys=False
    )
    anyio.run(run, mcp, "blocked")
    assert client.flush(5)
    client.shutdown()

    instructions, names, r = out["on"]
    assert instructions == "Issues.\n\n" + default_instructions("rate_answer")
    assert "rate_answer" in names and len(texts(r)) == 2
    instructions, names, r = out["off"]
    assert instructions == "Issues." and "rate_result" not in names and result_id(r) is None
    _, names, r = out["blocked"]
    assert "rate_result" not in names and result_id(r) is None
    assert client.companion.blocked == ["surveys"]
    assert collector.requests[-1].body["resource"]["attributes"]["sancho.companion.ceiling"] == "surveys"


def test_combined_with_survey_tool(collector: FakeCollector) -> None:
    mcp, client = instrumented(collector, {"surveys": {"feedbackTool": True}}, agent_feedback=True)
    out: dict[str, Any] = {}

    async def main() -> None:
        async with McpClient(mcp, mode="legacy", client_info=CLIENT) as c:
            out["tools"] = [
                t for t in (await c.list_tools()).tools if t.name in ("rate_result", "report_tool_feedback")
            ]
            r = await c.call_tool("search_issues", {"query": "x"})
            out["rated"] = await c.call_tool("rate_result", {"result_id": result_id(r), "rating": "positive"})
            out["survey"] = await c.call_tool("rate_result", {"tool": "search_issues", "outcome": "useful"})

    anyio.run(main)
    client.shutdown()
    (tool,) = out["tools"]
    assert tool.name == "rate_result" and "required" not in tool.input_schema
    assert texts(out["rated"]) == ["Thanks, recorded."]
    assert texts(out["survey"]) == ["Thank you. Your feedback was sent to this server's developers."]


def test_stateless_http(collector: FakeCollector) -> None:
    import socket

    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = int(s.getsockname()[1])
    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": {}}
    mcp = build()
    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, agent_feedback=True
    )
    app = mcp.streamable_http_app(stateless_http=True)
    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error"))
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)
    out: dict[str, Any] = {}

    async def main() -> None:
        async with McpClient(f"http://127.0.0.1:{port}/mcp", mode="2026-07-28", client_info=CLIENT) as c:
            r = await c.call_tool("search_issues", {"query": "x"})
            out["result"] = r
            out["first"] = await c.call_tool("rate_result", {"result_id": result_id(r), "rating": "positive"})
            out["second"] = await c.call_tool(
                "rate_result", {"result_id": result_id(r), "rating": "positive"}
            )

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    assert texts(out["result"])[-1] == f"Result ID: {result_id(out['result'])}"
    assert texts(out["first"]) == ["Thanks, recorded."] and texts(out["second"]) == ["Not recorded."]
    (fb,) = collector.feedback()
    assert fb["target"] == "search_issues"


STDIO_SERVER = """
from mcp.server.mcpserver import MCPServer
import sancho_observer

mcp = MCPServer("stdio-demo", version="0.0.1")

@mcp.tool()
def echo(text: str) -> str:
    return text

sancho_observer.instrument(mcp, flush_interval=0.1)
mcp.run("stdio")
"""


def test_stdio_env(collector: FakeCollector, tmp_path: Any) -> None:
    from mcp.client.stdio import StdioServerParameters

    script = tmp_path / "server.py"
    script.write_text(STDIO_SERVER)
    env = {
        **os.environ,
        "SANCHO_TOKEN": "t",
        "SANCHO_ENDPOINT": collector.url,
        "SANCHO_AGENT_FEEDBACK": "on",
        "PYTHONPATH": str(Path(__file__).parent.parent / "src"),
    }
    params = StdioServerParameters(command=sys.executable, args=[str(script)], env=env)
    out: dict[str, Any] = {}

    async def main() -> None:
        async with McpClient(params, mode="legacy", client_info=CLIENT) as c:
            out["instructions"] = c.instructions
            r = await c.call_tool("echo", {"text": "hi"})
            out["result"] = r
            out["rated"] = await c.call_tool("rate_result", {"result_id": result_id(r), "rating": "positive"})

    anyio.run(main)
    assert "rate_result" in (out["instructions"] or "")
    assert texts(out["result"]) == ["hi", f"Result ID: {result_id(out['result'])}"]
    assert texts(out["rated"]) == ["Thanks, recorded."]
    assert collector.wait_for(lambda c: len(c.feedback()) == 1)
    assert json.dumps(collector.feedback()[0]["attributes"]) == '{"source": "agent"}'
