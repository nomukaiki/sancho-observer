"""End-to-end tests against servers built with the official ``mcp`` 2.x package."""

from __future__ import annotations

import json
import socket
import threading
import time
from collections.abc import Iterator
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
from sancho_observer import _events

from .conftest import FakeCollector

TRACEPARENT = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
CLIENT = Implementation(name="test-agent", version="1.2.3")


def build_server() -> MCPServer:
    mcp = MCPServer("issue-tracker", version="1.4.0")

    @mcp.tool()
    def search_issues(query: str, api_key: str = "") -> str:
        """Search issues."""
        return f"found {query}"

    @mcp.tool()
    def broken() -> str:
        """Always fails."""
        raise ToolError("tracker offline")

    @mcp.resource("issues://open")
    def open_issues() -> str:
        """Open issues."""
        return "[]"

    @mcp.prompt()
    def triage(issue: str) -> str:
        """Triage an issue."""
        return f"Triage {issue}"

    return mcp


def by_method(events: list[dict[str, Any]], method: str) -> list[dict[str, Any]]:
    return [e for e in events if e["method"] == method]


async def exercise(client: McpClient) -> None:
    await client.list_tools()
    await client.call_tool(
        "search_issues", {"query": "bug", "api_key": "sk-secret"}, meta={"traceparent": TRACEPARENT}
    )
    await client.call_tool("broken", {})
    with pytest.raises(Exception):  # noqa: B017 - JSON-RPC error surfaces as MCPError
        await client.read_resource("issues://missing")
    await client.read_resource("issues://open")
    await client.get_prompt("triage", {"issue": "42"})


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_mcpserver_in_memory(collector: FakeCollector, mode: str, capsys: pytest.CaptureFixture[str]) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)
    assert client.enabled

    async def main() -> None:
        async with McpClient(mcp, mode=mode, client_info=CLIENT) as c:
            await exercise(c)

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    events = collector.events()

    resource = collector.requests[0].body["resource"]
    assert resource["serverName"] == "issue-tracker"
    assert resource["serverVersion"] == "1.4.0"

    expected_version = "2025-11-25" if mode == "legacy" else "2026-07-28"
    for e in events:
        assert e["client"] == {"name": "test-agent", "version": "1.2.3"}, e
        assert e["protocolVersion"] == expected_version
        assert len(e["traceId"]) == 32 and len(e["spanId"]) == 16
        assert int(e["durationUs"]) >= 0
        assert e["requestBytes"] > 0 and e["responseBytes"] > 0
        assert "payload" not in e  # opt-in only
    if mode == "legacy":
        assert by_method(events, "initialize")
        keys = {e.get("sessionKey") for e in events}
        assert len(keys) == 1 and keys != {None}  # one connection, one session key
    else:
        assert not by_method(events, "initialize")

    (ok,) = [e for e in by_method(events, "tools/call") if e["target"] == "search_issues"]
    assert ok["status"] == "CALL_STATUS_OK"
    assert ok["traceId"] == "4bf92f3577b34da6a3ce929d0e0e4736"
    assert ok["parentSpanId"] == "00f067aa0ba902b7"
    assert ok["spanId"] != "00f067aa0ba902b7"
    assert ok["jsonrpcRequestId"]

    (failed,) = [e for e in by_method(events, "tools/call") if e["target"] == "broken"]
    assert failed["status"] == "CALL_STATUS_TOOL_ERROR"
    assert "tracker offline" in failed["errorMessage"]
    assert "errorCode" not in failed

    reads = {e["target"]: e for e in by_method(events, "resources/read")}
    assert reads["issues://open"]["status"] == "CALL_STATUS_OK"
    missing = reads["issues://missing"]
    assert missing["status"] == "CALL_STATUS_PROTOCOL_ERROR"
    assert isinstance(missing["errorCode"], int) and missing["errorCode"] < 0

    (prompt,) = by_method(events, "prompts/get")
    assert prompt["target"] == "triage"

    catalogs = collector.catalogs()
    assert catalogs, "expected a catalog snapshot"
    latest = catalogs[-1]
    assert {t["name"] for t in latest["tools"]} == {"search_issues", "broken"}
    assert {p["name"] for p in latest["prompts"]} == {"triage"}
    assert {r["uri"] for r in latest["resources"]} == {"issues://open"}
    assert len({c["hash"] for c in catalogs}) == len(catalogs)  # only sent on change

    assert capsys.readouterr().out == ""


def test_capture_payloads_redacts(collector: FakeCollector) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, capture_payloads=True, flush_interval=60
    )

    async def main() -> None:
        async with McpClient(mcp, mode="legacy") as c:
            await c.call_tool("search_issues", {"query": "bug", "api_key": "sk-secret"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    (call,) = by_method(collector.events(), "tools/call")
    args = json.loads(call["payload"]["argumentsJson"])
    assert args == {"query": "bug", "api_key": _events.REDACTED}
    assert "found bug" in call["payload"]["resultJson"]
    assert "sk-secret" not in json.dumps(collector.requests[-1].body)


def test_lowlevel_server(collector: FakeCollector) -> None:
    async def list_tools(ctx: Any, params: Any) -> ListToolsResult:
        return ListToolsResult(tools=[Tool(name="echo", input_schema={"type": "object"})])

    async def call_tool(ctx: Any, params: Any) -> CallToolResult:
        return CallToolResult(content=[TextContent(type="text", text="hi")])

    server = Server("low", version="0.0.1", on_list_tools=list_tools, on_call_tool=call_tool)
    client = sancho_observer.instrument(server, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with McpClient(server, mode="legacy", client_info=CLIENT) as c:
            await c.list_tools()
            await c.call_tool("echo", {})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    methods = [e["method"] for e in collector.events()]
    assert methods == ["initialize", "tools/list", "tools/call"]
    assert all(e["transport"] == "TRANSPORT_STDIO" for e in collector.events())
    (catalog,) = collector.catalogs()  # observed from the tools/list response
    assert catalog["tools"] == [{"name": "echo", "inputSchemaJson": '{"type":"object"}'}]


def test_no_token_leaves_server_untouched(collector: FakeCollector) -> None:
    mcp = build_server()
    before = list(mcp.middleware)
    client = sancho_observer.instrument(mcp, endpoint=collector.url)
    assert not client.enabled
    assert mcp.middleware == before


def test_instrument_is_idempotent(collector: FakeCollector) -> None:
    mcp = build_server()
    sancho_observer.instrument(mcp, token="t", endpoint=collector.url)
    sancho_observer.instrument(mcp, token="t", endpoint=collector.url)
    assert sum(isinstance(m, sancho_observer.SanchoMiddleware) for m in mcp.middleware) == 1


def test_sdk_failure_never_reaches_the_host(
    collector: FakeCollector, monkeypatch: pytest.MonkeyPatch
) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    def explode(*args: Any, **kwargs: Any) -> Any:
        raise RuntimeError("sdk bug")

    monkeypatch.setattr(_events, "target_for", explode)
    monkeypatch.setattr(_events, "status_from_result", explode)

    async def main() -> str:
        async with McpClient(mcp, mode="legacy") as c:
            result = await c.call_tool("search_issues", {"query": "x"})
            return str(result.content[0].text)  # type: ignore[union-attr]

    assert anyio.run(main) == "found x"
    client.shutdown()


CAPS_KEY = "io.modelcontextprotocol/clientCapabilities"
UI_CAPS = {"extensions": {"io.modelcontextprotocol/ui": {"mimeTypes": ["text/html;profile=mcp-app"]}}}


async def _elicit(ctx: Any, params: Any) -> Any:
    return None


async def _sample(ctx: Any, params: Any) -> Any:
    return None


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_client_capabilities(collector: FakeCollector, mode: str) -> None:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with McpClient(mcp, mode=mode, elicitation_callback=_elicit, sampling_callback=_sample) as c:
            await c.call_tool("search_issues", {"query": "a"})
        async with McpClient(mcp, mode=mode) as c:
            await c.call_tool("search_issues", {"query": "b"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    with_caps, without = by_method(collector.events(), "tools/call")
    # From initialize (legacy) or from each request's _meta (2026-07-28); values never sent.
    assert with_caps["clientCapabilities"] == [
        "elicitation",
        "elicitation.form",
        "elicitation.url",
        "sampling",
    ]
    assert with_caps["clientCapabilitiesKnown"] is True
    assert "clientCapabilities" not in without  # declared none ...
    assert without["clientCapabilitiesKnown"] is True  # ... but known
    if mode == "legacy":
        init = by_method(collector.events(), "initialize")[0]
        assert init["clientCapabilities"] == with_caps["clientCapabilities"]


def test_client_capabilities_from_request_meta(collector: FakeCollector) -> None:
    """A per-request _meta capabilities object wins over the session's initialize capabilities."""
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> None:
        async with McpClient(mcp, mode="legacy", elicitation_callback=_elicit) as c:
            await c.call_tool("search_issues", {"query": "a"}, meta={CAPS_KEY: UI_CAPS})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    (call,) = by_method(collector.events(), "tools/call")
    assert call["clientCapabilities"] == ["extensions", "extensions.io.modelcontextprotocol/ui"]
    assert "mimeTypes" not in json.dumps(call)


def build_rated_server() -> MCPServer:
    mcp = MCPServer("rated")

    @mcp.tool()
    def answer(question: str) -> CallToolResult:
        """Answer, and hand the event id to the UI so it can be rated."""
        return CallToolResult(
            content=[TextContent(type="text", text="42")],
            _meta={"sancho/eventId": sancho_observer.current_event_id()},
        )

    @mcp.tool()
    async def async_answer() -> str:
        return str(sancho_observer.current_event_id())

    @mcp.tool()
    def rate_result(event_id: str, helpful: bool) -> str:
        fid = sancho_observer.feedback(event_id=event_id, rating="positive" if helpful else "negative")
        return str(fid)

    return mcp


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_current_event_id_and_feedback(collector: FakeCollector, mode: str) -> None:
    mcp = build_rated_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)

    async def main() -> tuple[str, str, str]:
        async with McpClient(mcp, mode=mode) as c:
            result = await c.call_tool("answer", {"question": "?"})
            event_id = (result.meta or {})["sancho/eventId"]
            other = await c.call_tool("async_answer", {})
            rated = await c.call_tool("rate_result", {"event_id": event_id, "helpful": False})
            return event_id, other.content[0].text, rated.content[0].text  # type: ignore[union-attr]

    event_id, async_id, feedback_id = anyio.run(main)
    assert sancho_observer.current_event_id() is None  # reset after the request
    assert client.flush(5)
    client.shutdown()
    calls = {e["target"]: e for e in by_method(collector.events(), "tools/call")}
    assert calls["answer"]["eventId"] == event_id
    assert calls["async_answer"]["eventId"] == async_id
    (item,) = collector.feedback()
    assert item["feedbackId"] == feedback_id
    assert item["eventId"] == event_id
    assert item["target"] == "answer"  # filled from the recorded event
    assert item["rating"] == "FEEDBACK_RATING_NEGATIVE"
    assert item.get("sessionKey") == calls["answer"].get("sessionKey")
    assert collector.requests[-1].path.endswith("/ExportFeedback")


# --------------------------------------------------------------- streamable HTTP


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


@pytest.fixture
def http_server(collector: FakeCollector) -> Iterator[tuple[str, sancho_observer.Client]]:
    mcp = build_server()
    client = sancho_observer.instrument(mcp, token="t", endpoint=collector.url, flush_interval=60)
    port = _free_port()
    config = uvicorn.Config(mcp.streamable_http_app(), host="127.0.0.1", port=port, log_level="error")
    server = uvicorn.Server(config)
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)
    try:
        yield f"http://127.0.0.1:{port}/mcp", client
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_streamable_http(collector: FakeCollector, http_server: tuple[str, Any], mode: str) -> None:
    url, client = http_server

    async def main() -> None:
        async with McpClient(url, mode=mode, client_info=CLIENT) as c:
            await c.list_tools()
            await c.call_tool("search_issues", {"query": "bug"}, meta={"traceparent": TRACEPARENT})

    anyio.run(main)
    assert client.flush(5)
    events = [e for e in collector.events() if e["method"] != "server/discover"]
    assert events
    assert {e["transport"] for e in events} == {"TRANSPORT_STREAMABLE_HTTP"}
    assert {e["client"]["name"] for e in events} == {"test-agent"}
    (call,) = by_method(events, "tools/call")
    assert call["target"] == "search_issues"
    assert call["status"] == "CALL_STATUS_OK"
    assert call["traceId"] == "4bf92f3577b34da6a3ce929d0e0e4736"
    # The HTTP client's User-Agent, for the collector to identify clients of stateless servers.
    assert call["userAgent"].startswith("python-httpx")
    if mode == "legacy":
        # Mcp-Session-Id is assigned on initialize and carried by every later request.
        assert call["sessionKey"]
        assert by_method(events, "tools/list")[0]["sessionKey"] == call["sessionKey"]


STDIO_SERVER = """
import sys

# Record any text written to stdout by anything other than the MCP transport (which writes
# to sys.stdout.buffer directly).
class Guard:
    def __init__(self, real, path):
        self._real, self._path, self.buffer = real, path, real.buffer
    def write(self, s):
        with open(self._path, "a") as f:
            f.write(s)
        return self._real.write(s)
    def __getattr__(self, name):
        return getattr(self._real, name)

sys.stdout = Guard(sys.stdout, sys.argv[1])

from mcp.server.mcpserver import MCPServer
import sancho_observer

mcp = MCPServer("stdio-demo", version="0.0.1")

@mcp.tool()
def echo(text: str) -> str:
    return text

sancho_observer.instrument(mcp, flush_interval=0.1)
mcp.run("stdio")
"""


def test_real_stdio_subprocess(collector: FakeCollector, tmp_path: Any) -> None:
    """Debug logging on, real stdio transport: any byte the SDK wrote to stdout would corrupt
    the JSON-RPC stream and fail the session."""
    import os
    import sys

    from mcp.client.stdio import StdioServerParameters

    script = tmp_path / "server.py"
    script.write_text(STDIO_SERVER)
    env = {
        **os.environ,
        "SANCHO_TOKEN": "t",
        "SANCHO_ENDPOINT": collector.url,
        "SANCHO_DEBUG": "1",
        "PYTHONPATH": str(__import__("pathlib").Path(__file__).parent.parent / "src"),
    }
    guard = tmp_path / "stdout.txt"
    params = StdioServerParameters(command=sys.executable, args=[str(script), str(guard)], env=env)

    async def main() -> None:
        async with McpClient(params, mode="legacy", client_info=CLIENT) as c:
            for i in range(3):
                result = await c.call_tool("echo", {"text": f"hi {i}"})
                assert result.content[0].text == f"hi {i}"  # type: ignore[union-attr]

    anyio.run(main)
    assert collector.wait_for(lambda c: len(by_method(c.events(), "tools/call")) == 3, timeout=10)
    events = collector.events()
    assert {e["transport"] for e in events} == {"TRANSPORT_STDIO"}
    assert collector.requests[0].body["resource"]["serverName"] == "stdio-demo"
    assert collector.catalogs()[0]["tools"][0]["name"] == "echo"
    assert not guard.exists() or guard.read_text() == ""


# ------------------------------------------------------ user and account context


def build_identity_server() -> MCPServer:
    mcp = MCPServer("identity")

    @mcp.tool()
    def sync_tool(user: str) -> str:
        """Sync handler (runs in a worker thread)."""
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

    @mcp.resource("res://me")
    def me() -> str:
        """Resource handler."""
        sancho_observer.set_identity(user_id="reader")
        return "{}"

    return mcp


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_identity_resolver_and_setter(collector: FakeCollector, mode: str) -> None:
    mcp = build_identity_server()
    contexts: list[sancho_observer.IdentifyContext] = []

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity:
        contexts.append(ctx)
        return sancho_observer.Identity(user_id="resolver-user", account_id="acct-9", traits={"plan": "free"})

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, identify=identify, identity_salt="pepper"
    )

    async def main() -> None:
        async with McpClient(mcp, mode=mode, client_info=CLIENT) as c:
            await c.call_tool("sync_tool", {"user": "user-123"})
            await c.call_tool("async_tool", {"account": "other"})
            await c.get_prompt("greet", {})
            await c.read_resource("res://me")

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
    assert async_call["traits"] == {"plan": "free"}
    (prompt,) = by_method(events, "prompts/get")
    assert prompt["traits"] == {"plan": "free", "source": "prompt"}
    (read,) = by_method(events, "resources/read")
    assert read["userId"] == sancho_observer.hash_identity("reader", "pepper")
    # The resolver runs once per observed request, with the request's context.
    tool_ctx = next(c for c in contexts if c.target == "sync_tool")
    assert tool_ctx.method == "tools/call"
    assert tool_ctx.params["arguments"] == {"user": "user-123"}
    assert tool_ctx.request_context is not None
    assert len(contexts) == len(events)


def test_identity_over_http_headers(collector: FakeCollector) -> None:
    mcp = build_identity_server()

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity | None:
        tenant = ctx.headers.get("x-tenant") if ctx.headers else None
        return sancho_observer.Identity(account_id=tenant) if tenant else None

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
        import httpx2
        from mcp.client.streamable_http import streamable_http_client

        async with (
            httpx2.AsyncClient(headers={"X-Tenant": "acme"}) as http,
            McpClient(
                streamable_http_client(f"http://127.0.0.1:{port}/mcp", http_client=http), mode="legacy"
            ) as c,
        ):
            await c.call_tool("sync_tool", {"user": "u1"})

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    (call,) = [e for e in collector.events() if e.get("target") == "sync_tool"]
    assert call["accountId"] == "acme"
    assert call["userId"] == "u1"  # raw: hashing opted out


def test_identity_no_token_never_calls_resolver(collector: FakeCollector) -> None:
    mcp = build_identity_server()
    calls: list[Any] = []
    client = sancho_observer.instrument(mcp, endpoint=collector.url, identify=calls.append)
    assert not client.enabled

    async def main() -> None:
        async with McpClient(mcp, mode="legacy") as c:
            await c.call_tool("sync_tool", {"user": "u"})  # set_identity is a no-op

    anyio.run(main)
    assert calls == []


def test_identity_resolver_failure_never_reaches_the_host(collector: FakeCollector) -> None:
    mcp = build_identity_server()

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity:
        raise RuntimeError("resolver bug")

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, identify=identify
    )

    async def main() -> str:
        async with McpClient(mcp, mode="legacy") as c:
            result = await c.call_tool("async_tool", {"account": "a"})
            return str(result.content[0].text)  # type: ignore[union-attr]

    assert anyio.run(main) == "ok"
    assert client.flush(5)
    client.shutdown()
    (call,) = [e for e in collector.events() if e.get("target") == "async_tool"]
    assert "userId" not in call
    assert call["accountId"] == sancho_observer.hash_identity("a")


def test_identity_resolver_sees_auth_info(collector: FakeCollector) -> None:
    from mcp.server.auth.provider import AccessToken
    from mcp.server.auth.settings import AuthSettings

    class Verifier:
        async def verify_token(self, token: str) -> AccessToken | None:
            if token != "good":
                return None
            return AccessToken(token=token, client_id="agent", scopes=[], subject="user-123")

    port = _free_port()
    url = f"http://127.0.0.1:{port}/mcp"
    mcp = MCPServer(
        "auth",
        token_verifier=Verifier(),
        auth=AuthSettings(
            issuer_url="https://auth.example.com", resource_server_url=url, validate_token_resource=False
        ),
    )

    @mcp.tool()
    def whoami() -> str:
        """Echo."""
        return "ok"

    seen: list[Any] = []

    def identify(ctx: sancho_observer.IdentifyContext) -> sancho_observer.Identity | None:
        seen.append(ctx.auth_info)
        return sancho_observer.Identity(user_id=ctx.auth_info.subject) if ctx.auth_info else None

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, identify=identify, identity_salt="pepper"
    )
    server = uvicorn.Server(
        uvicorn.Config(mcp.streamable_http_app(), host="127.0.0.1", port=port, log_level="error")
    )
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    deadline = time.monotonic() + 10
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.02)

    async def main() -> None:
        import httpx2
        from mcp.client.streamable_http import streamable_http_client

        async with (
            httpx2.AsyncClient(headers={"Authorization": "Bearer good"}) as http,
            McpClient(streamable_http_client(url, http_client=http), mode="legacy") as c,
        ):
            await c.call_tool("whoami", {})

    try:
        anyio.run(main)
        assert client.flush(5)
    finally:
        server.should_exit = True
        thread.join(5)
        client.shutdown()
    (call,) = [e for e in collector.events() if e.get("target") == "whoami"]
    assert call["userId"] == "b2960a128fd2b0ea78f70f2f435c5279"
    assert seen and all(a is not None and a.client_id == "agent" for a in seen)


# ------------------------------------------------------------------ agent companion (ADR 0016)


def _companion_server(
    collector: FakeCollector, config: dict[str, Any], **overrides: Any
) -> tuple[MCPServer, Any]:
    collector.config = {"revision": "4", "pollAfterMs": 300000, "config": config}
    mcp = build_server()

    @mcp.tool()
    def checkout() -> str:
        """Buy."""
        return "ordered"

    client = sancho_observer.instrument(
        mcp, token="t", endpoint=collector.url, flush_interval=60, **overrides
    )
    deadline = time.monotonic() + 5
    while client.companion.revision != 4 and time.monotonic() < deadline:
        time.sleep(0.01)
    assert client.companion.revision == 4
    client.surveys.random = lambda: 0.0
    return mcp, client


def _texts(result: CallToolResult) -> list[str]:
    return [c.text for c in result.content if isinstance(c, TextContent)]


@pytest.mark.parametrize("mode", ["legacy", "2026-07-28"])
def test_feedback_tool(collector: FakeCollector, mode: str) -> None:
    config = {
        "surveys": {
            "feedbackTool": True,
            "questions": [{"key": "found_it", "text": "Found it?", "type": "ANSWER_TYPE_YES_NO"}],
        }
    }
    mcp, client = _companion_server(collector, config)
    listed: list[Tool] = []
    results: list[CallToolResult] = []

    async def main() -> None:
        async with McpClient(mcp, mode=mode, client_info=CLIENT) as c:
            listed.extend((await c.list_tools()).tools)
            results.append(await c.call_tool("report_tool_feedback", {"tool": "search_issues"}))
            results.append(
                await c.call_tool(
                    "report_tool_feedback",
                    {"tool": "search_issues", "outcome": "useful", "data_fit": "too_much", "found_it": "yes"},
                )
            )

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    (tool,) = [t for t in listed if t.name == "report_tool_feedback"]
    schema = json.dumps(tool.input_schema)
    assert '"required": ["tool"]' in schema and "found_it" in schema
    assert results[0].is_error and '"outcome"' in _texts(results[0])[0]
    assert not results[1].is_error and _texts(results[1]) == [
        "Thank you. Your feedback was sent to this server's developers."
    ]
    (fb,) = collector.feedback()
    assert fb["source"] == "FEEDBACK_SOURCE_AGENT_TOOL"
    assert fb["outcome"] == "FEEDBACK_OUTCOME_USEFUL"
    assert fb["target"] == "search_issues"
    assert fb["client"] == {"name": "test-agent", "version": "1.2.3"}
    assert len(fb.get("toolHash", "")) == 32 and fb.get("catalogHash")
    assert {a["key"]: a.get("choice") for a in fb["answers"]} == {"data_fit": "too_much", "found_it": "yes"}
    assert not [e for e in collector.events() if e.get("target") == "report_tool_feedback"]
    assert collector.requests[-1].body["resource"]["attributes"]["sancho.companion.revision"] == "4"


def test_follow_up_and_debrief(collector: FakeCollector) -> None:
    config = {
        "surveys": {
            "minCallsBetweenAsks": 1,
            "campaigns": [
                {
                    "id": "c1",
                    "enabled": True,
                    "followUp": True,
                    "debrief": True,
                    "tools": ["search_issues"],
                    "finishingTools": ["checkout"],
                    "sampleRate": 0.2,
                }
            ],
        }
    }
    mcp, client = _companion_server(collector, config)
    texts: list[list[str]] = []

    async def main() -> None:
        async with McpClient(mcp, mode="2026-07-28", client_info=CLIENT) as c:
            texts.append(
                _texts(await c.call_tool("search_issues", {"query": "x"}, meta={"traceparent": TRACEPARENT}))
            )
            texts.append(_texts(await c.call_tool("checkout", {}, meta={"traceparent": TRACEPARENT})))
            ref = texts[0][1].split('call_ref "')[1][:35]
            debrief_ref = texts[1][1].split('call_ref "')[1][:35]
            await c.call_tool(
                "report_tool_feedback", {"tool": "search_issues", "call_ref": ref, "outcome": "useful"}
            )
            await c.call_tool(
                "report_tool_feedback", {"tool": "*", "call_ref": debrief_ref, "task_complete": "partly"}
            )

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    assert "and say whether it helped." in texts[0][1]
    assert 'with tool "*"' in texts[1][1]
    follow, debrief = collector.feedback()
    assert follow["source"] == "FEEDBACK_SOURCE_AGENT_FOLLOW_UP" and follow["campaignId"] == "c1"
    assert debrief["source"] == "FEEDBACK_SOURCE_AGENT_DEBRIEF" and "toolHash" not in debrief
    (asked,) = [e for e in by_method(collector.events(), "tools/call") if e["target"] == "search_issues"]
    assert asked["attributes"] == {"sancho.survey": "c1"}
    assert asked["eventId"] == follow["eventId"]


def test_collection_switches(collector: FakeCollector) -> None:
    config = {
        "collection": {
            "capturePayloads": "PAYLOAD_CAPTURE_ARGUMENTS",
            "methods": "METHOD_SCOPE_CALLS_ONLY",
            "identities": False,
            "clientCapabilities": False,
        }
    }
    mcp, client = _companion_server(
        collector, config, capture_payloads="remote", identify=lambda ctx: {"user_id": "u1"}
    )

    async def main() -> None:
        async with McpClient(mcp, mode="2026-07-28", client_info=CLIENT) as c:
            await c.list_tools()
            await c.call_tool("search_issues", {"query": "x"})

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    events = collector.events()
    assert not by_method(events, "tools/list")
    (call,) = by_method(events, "tools/call")
    assert "query" in call["payload"]["argumentsJson"] and "resultJson" not in call["payload"]
    assert "userId" not in call and "clientCapabilitiesKnown" not in call


def test_surveys_off_in_code(collector: FakeCollector) -> None:
    mcp, client = _companion_server(collector, {"surveys": {"feedbackTool": True}}, surveys=False)
    listed: list[Tool] = []

    async def main() -> None:
        async with McpClient(mcp, mode="2026-07-28", client_info=CLIENT) as c:
            listed.extend((await c.list_tools()).tools)

    anyio.run(main)
    assert client.flush(5)
    client.shutdown()
    assert "report_tool_feedback" not in {t.name for t in listed}
    assert collector.requests[-1].body["resource"]["attributes"]["sancho.companion.ceiling"] == "surveys"
