"""Instrumentation for servers built with the official ``mcp`` Python SDK.

* mcp 2.x: ``Server`` and ``MCPServer`` expose a context-tier middleware chain; we add one
  middleware at the outermost position.
* mcp 1.x: the low-level ``Server`` (also inside ``FastMCP``) dispatches every request
  through ``Server._handle_request``; we wrap it on the instance and observe the response
  passed to ``RequestResponder.respond``.

Everything here is defensive: a failure inside the SDK is swallowed (logged with
``SANCHO_DEBUG``) and never changes what the host server does.
"""

from __future__ import annotations

import asyncio
import contextlib
import importlib
import threading
import time
import uuid
from collections.abc import Iterator, Mapping
from typing import Any

from . import _companion as comp
from . import _events as ev
from . import _identity as ident
from . import _rating as rt
from ._client import Client, _reset_current_event, _set_current_event
from ._config import Options

_MARK = "_sancho_observer_instrumented"
_LIST_SECTIONS = {
    "tools/list": ("tools", "tools"),
    "prompts/list": ("prompts", "prompts"),
    "resources/list": ("resources", "resources"),
    "resources/templates/list": ("templates", "resourceTemplates"),
}
_REFRESH_INTERVAL = 30.0


class _Call:
    """In-flight request state."""

    __slots__ = (
        "arguments",
        "capabilities",
        "client",
        "done",
        "event_id",
        "identity",
        "identity_slot",
        "method",
        "parent_span_id",
        "perf_start",
        "protocol_version",
        "request_bytes",
        "request_id",
        "session_key",
        "span_id",
        "start_ns",
        "survey",
        "target",
        "trace_id",
        "transport",
        "user_agent",
    )

    def __init__(self) -> None:
        self.done = False
        self.identity: Any = None
        self.identity_slot = ident._Slot()
        self.arguments: Any = None
        self.capabilities: list[str] | None = None  # None: not visible for this request
        self.client: dict[str, str] | None = None
        self.event_id = ""
        self.method = ""
        self.parent_span_id = ""
        self.perf_start = 0
        self.protocol_version = ""
        self.request_bytes = 0
        self.request_id: Any = None
        self.session_key = ""
        self.span_id = ""
        self.start_ns = 0
        self.survey = ""
        self.target = ""
        self.trace_id = ""
        self.transport = ev.TRANSPORT_OTHER
        self.user_agent = ""


class _Recorder:
    def __init__(self, client: Client, high_level: Any, transport: str | None) -> None:
        self.client = client
        self.high_level = high_level
        self.transport_override = ev.TRANSPORTS.get(transport.lower()) if transport else None
        self.catalog = ev.Catalog()
        self._lock = threading.Lock()
        self._last_refresh = 0.0
        self._tasks: set[asyncio.Task[None]] = set()

    # ---------------------------------------------------------------- common

    def begin(
        self,
        *,
        method: str,
        params: Any,
        request_id: Any,
        meta: Any,
        protocol_version: str,
        fallback_client: Any,
        session_key: str,
        transport: str,
        user_agent: str = "",
        fallback_capabilities: Any = None,
        headers: Mapping[str, str] | None = None,
        session_id: str | None = None,
        request_context: Any = None,
        http_request: Any = None,
    ) -> _Call:
        call = _Call()
        call.event_id = str(uuid.uuid4())
        call.start_ns = time.time_ns()
        call.perf_start = time.perf_counter_ns()
        call.method = method
        call.request_id = request_id
        call.target = ev.target_for(method, params)
        meta_map = ev.to_jsonable(meta) if meta is not None else None
        if not isinstance(meta_map, Mapping):
            meta_map = ev.get(params, "_meta") if params is not None else None
            meta_map = ev.to_jsonable(meta_map) if meta_map is not None else None
        if not isinstance(meta_map, Mapping):
            meta_map = {}
        call.client = ev.client_info(meta_map.get(ev.CLIENT_INFO_META_KEY)) or ev.client_info(fallback_client)
        if call.client is None and method == "initialize":
            call.client = ev.client_info(ev.get(params, "clientInfo", "client_info"))
        # Capabilities: per-request _meta (2026-07-28), else the session's initialize params.
        caps = ev.capabilities_object(meta_map.get(ev.CLIENT_CAPABILITIES_META_KEY))
        if caps is None:
            caps = ev.capabilities_object(fallback_capabilities)
        if caps is None and method == "initialize":
            caps = ev.capabilities_object(ev.get(params, "capabilities"))
        if caps is not None:
            call.capabilities = ev.capability_keys(caps)
        call.protocol_version = str(meta_map.get(ev.PROTOCOL_VERSION_META_KEY) or protocol_version or "")
        parent = ev.parse_traceparent(meta_map.get("traceparent"))
        if parent:
            call.trace_id, call.parent_span_id = parent
        else:
            call.trace_id = ev.new_trace_id()
        call.span_id = ev.new_span_id()
        call.session_key = session_key
        call.transport = self.transport_override or transport
        call.user_agent = user_agent
        body: dict[str, Any] = {"method": method}
        if params:
            body["params"] = ev.to_jsonable(params)
        call.request_bytes = ev.message_size(request_id, body)
        if self.client.companion.payload_mode() != comp.PAYLOADS_OFF:
            call.arguments = ev.payload_arguments(method, params)
        identify = self.client.config.identify
        if identify is not None:
            try:
                call.identity = identify(
                    ident.IdentifyContext(
                        method=method,
                        target=call.target,
                        params=ev.to_jsonable(params) if params is not None else None,
                        headers=headers,
                        session_id=session_id or None,
                        auth_info=ident.auth_info(http_request),
                        request_context=request_context,
                        http_request=http_request,
                    )
                )
                if asyncio.iscoroutine(call.identity):
                    call.identity.close()
                    call.identity = None
                    self.client.log.debug("identify must be a plain function, not async; ignored")
            except Exception as exc:
                self.client.log.debug(f"identify failed: {exc!r}")
        self.client._remember(call.event_id, call.target, call.session_key, request_id)
        return call

    @contextlib.contextmanager
    def handling(self, call: _Call | None) -> Iterator[None]:
        """Make ``call`` the target of :func:`set_identity` while the handler runs."""
        if call is None:
            yield
            return
        token = None
        try:
            token = ident._current.set(call.identity_slot)
        except Exception as exc:
            self.client.log.debug(f"identity context failed: {exc!r}")
        try:
            yield
        finally:
            if token is not None:
                with contextlib.suppress(Exception):
                    ident._current.reset(token)

    def finish_result(self, call: _Call, result: Any) -> None:
        if call.done:
            return
        call.done = True
        data = ev.to_jsonable(result)
        status, message = ev.status_from_result(call.method, data)
        self._observe_list(call, data)
        self._emit(call, status, None, message, ev.message_size(call.request_id, {"result": data}), data)

    def finish_error(self, call: _Call, code: Any, message: Any, data: Any = None) -> None:
        if call.done:
            return
        call.done = True
        try:
            code_int: int | None = int(code)
        except (TypeError, ValueError):
            code_int = ev.INTERNAL_ERROR
        error: dict[str, Any] = {"code": code_int, "message": str(message or "")}
        if data is not None:
            error["data"] = ev.to_jsonable(data)
        size = ev.message_size(call.request_id, {"error": error})
        self._emit(call, ev.STATUS_PROTOCOL_ERROR, code_int, ev.error_message(message), size, error)

    def finish_cancelled(self, call: _Call) -> None:
        if call.done:
            return
        call.done = True
        self._emit(call, ev.STATUS_CANCELLED, None, "", 0, None)

    def finish_exception(self, call: _Call, exc: BaseException) -> None:
        if isinstance(exc, (asyncio.CancelledError, KeyboardInterrupt, SystemExit)) or _is_cancelled(exc):
            self.finish_cancelled(call)
            return
        error = ev.get(exc, "error")
        code = ev.get(error, "code") if error is not None else None
        if code is not None:
            self.finish_error(call, code, ev.get(error, "message"), ev.get(error, "data"))
        elif type(exc).__name__ == "ValidationError":
            self.finish_error(call, ev.INVALID_PARAMS, "Invalid request parameters")
        else:
            self.finish_error(call, ev.INTERNAL_ERROR, str(exc) or type(exc).__name__)

    def _emit(
        self,
        call: _Call,
        status: str,
        error_code: int | None,
        message: str,
        response_bytes: int,
        response: Any,
    ) -> None:
        state = self.client.companion
        if state.calls_only() and call.method not in comp.CALL_METHODS:
            return
        duration_us = max(0, (time.perf_counter_ns() - call.perf_start) // 1000)
        event: dict[str, Any] = {
            "eventId": call.event_id or str(uuid.uuid4()),
            "startTimeUnixNano": str(call.start_ns),
            "durationUs": str(duration_us),
            "method": call.method,
            "status": status,
            "transport": call.transport,
            "traceId": call.trace_id,
            "spanId": call.span_id,
        }
        if call.target:
            event["target"] = call.target
        if error_code is not None:
            event["errorCode"] = error_code
        if message:
            event["errorMessage"] = message
        if call.client:
            event["client"] = call.client
        if call.protocol_version:
            event["protocolVersion"] = call.protocol_version
        if call.parent_span_id:
            event["parentSpanId"] = call.parent_span_id
        if call.session_key:
            event["sessionKey"] = call.session_key
        if call.user_agent:
            event["userAgent"] = call.user_agent
        if call.capabilities is not None and state.client_capabilities():
            if call.capabilities:
                event["clientCapabilities"] = call.capabilities
            event["clientCapabilitiesKnown"] = True
        if call.survey:
            event["attributes"] = {comp.ATTR_SURVEY: call.survey}
        if call.request_id is not None:
            event["jsonrpcRequestId"] = str(call.request_id)
        if call.request_bytes:
            event["requestBytes"] = min(call.request_bytes, 2**32 - 1)
        if response_bytes:
            event["responseBytes"] = min(response_bytes, 2**32 - 1)
        # Hashed here, when the event is built: nothing raw is queued.
        call.identity_slot.closed = True
        cfg = self.client.config
        if state.identities():
            try:
                event.update(
                    ident.wire_fields(
                        call.identity, call.identity_slot, cfg.hash_identities, cfg.identity_salt
                    )
                )
            except Exception as exc:
                self.client.log.debug(f"identity failed: {exc!r}")
        mode = state.payload_mode()
        if mode != comp.PAYLOADS_OFF:
            try:
                out = response if mode == comp.PAYLOADS_ALL else None
                payload = ev.build_payload(call.arguments, out, self.client.config.redact)
                if mode == comp.PAYLOADS_ARGUMENTS:
                    payload.pop("resultJson", None)
                event["payload"] = payload
            except Exception as exc:
                self.client.log.debug(f"payload capture failed: {exc!r}")
        self.client.record(event)

    # ------------------------------------------------------- agent companion

    def _survey_key(self, call: _Call) -> str:
        return comp.survey_key(call.session_key, call.trace_id if call.parent_span_id else "", call.client)

    def feedback_tool_call(self, call: _Call, params: Any) -> dict[str, Any] | None:
        """The result of a call of the agent companion's feedback tool (ADR 0016), or None
        when ``call`` is not one (the server then handles it). The call is not recorded."""
        try:
            if call.method != "tools/call":
                return None
            state = self.client.companion
            rating = self.client.rating()
            name = rating.tool_name if rating else state.tool_name()
            if (
                call.target != name
                or (rating is None and not state.feedback_tool_enabled())
                or self.client.server_has_tool(name)
            ):
                return None
            args = ev.to_jsonable(ev.get(params, "arguments"))

            def reply(text: str, is_error: bool) -> dict[str, Any]:
                return {"content": [{"type": "text", "text": text}], "isError": is_error}

            if rating is not None:
                parsed = rt.parse_rating(args)
                if parsed is not None:
                    call.done = True
                    got, problem = parsed
                    if got is None:
                        return reply(problem or "", True)
                    ok = self.client.rate(got, call.session_key, call.client)
                    return reply(rt.RATED_TEXT if ok else rt.NOT_RATED_TEXT, False)
                if not state.feedback_tool_enabled():
                    call.done = True
                    return reply('Give "result_id" and "rating" ("positive" or "negative").', True)
            item, problem = self.client.surveys.answer(
                state, args if args is not None else {}, self._survey_key(call)
            )
            call.done = True  # the feedback tool's own calls are not recorded
            if problem:
                return reply(problem, True)
            if item is not None:
                if call.session_key:
                    item["sessionKey"] = call.session_key
                if call.client:
                    item["client"] = call.client
                catalog_hash, tool_h = self.client.hashes(item["target"])
                if catalog_hash:
                    item["catalogHash"] = catalog_hash
                if tool_h:
                    item["toolHash"] = tool_h
                self.client.queue_feedback(item)
            return {"content": [{"type": "text", "text": comp.THANKS_TEXT}], "isError": False}
        except Exception as exc:
            self.client.log.debug(f"feedback tool failed: {exc!r}")
            return None

    def ask(self, call: _Call, is_error: bool) -> str | None:
        """The survey ask to append to a tool result, if any (sets the call's campaign)."""
        try:
            if call.method != "tools/call" or not call.target:
                return None
            got = self.client.surveys.on_tool_result(
                self.client.companion, self._survey_key(call), call.target, call.event_id, is_error
            )
            if got is None:
                return None
            call.survey = got[1]
            return got[0]
        except Exception as exc:
            self.client.log.debug(f"survey failed: {exc!r}")
            return None

    def list_addition(self, call: _Call, params: Any) -> dict[str, Any] | None:
        """The feedback tool's definition to add to this tools/list result, or None."""
        try:
            if call.method != "tools/list" or ev.get(params, "cursor"):
                return None
            return self.feedback_tool()
        except Exception as exc:
            self.client.log.debug(f"feedback tool listing failed: {exc!r}")
            return None

    def feedback_tool(self) -> dict[str, Any] | None:
        """The feedback tool: the rating tool, the survey tool, or both in one; None when off."""
        state = self.client.companion
        rating = self.client.rating()
        surveys_on = state.feedback_tool_enabled()
        if rating is None:
            if not surveys_on or self.client.server_has_tool(state.tool_name()):
                return None
            return comp.feedback_tool_definition(state)
        if surveys_on:
            return rt.with_rating_properties(comp.feedback_tool_definition(state), rating.tool_name)
        return rt.rate_tool_definition(rating)

    def catalog_extras(self) -> list[dict[str, Any]]:
        """The rating tool, for catalog snapshots (it is part of what agents see)."""
        try:
            if self.client.rating() is None:
                return []
            tool = self.feedback_tool()
            return [tool] if tool else []
        except Exception as exc:
            self.client.log.debug(f"catalog extras failed: {exc!r}")
            return []

    def result_rating(self, call: _Call, is_error: bool) -> rt.Rating | None:
        """The rating in effect when a successful tool result should carry its result ID."""
        try:
            if call.method != "tools/call" or not call.target or is_error:
                return None
            return self.client.rating()
        except Exception as exc:
            self.client.log.debug(f"result rating failed: {exc!r}")
            return None

    def instructions(self, own: Any) -> str | None:
        """The server instructions with the rating paragraph, or None to leave them as they are."""
        try:
            rating = self.client.rating()
            if rating is None or not rating.instructions:
                return None
            if isinstance(own, str) and own.strip():
                return f"{own}\n\n{rating.instructions}"
            return rating.instructions
        except Exception as exc:
            self.client.log.debug(f"instructions failed: {exc!r}")
            return None

    def stdio_session_key(self) -> str:
        """One stdio process serves exactly one client: the process instance id groups its calls."""
        return self.client.instance_id

    # --------------------------------------------------------------- catalog

    def _observe_list(self, call: _Call, data: Any) -> None:
        spec = _LIST_SECTIONS.get(call.method)
        if spec is None or not isinstance(data, Mapping) or data.get("nextCursor"):
            return
        items = data.get(spec[1])
        if not isinstance(items, list):
            return
        with self._lock:
            self.catalog.update(spec[0], items)
            snap = self.catalog.snapshot_if_changed(self.catalog_extras())
        if snap:
            self.client.record_catalog(snap)

    async def refresh_catalog(self) -> None:
        """Read the catalog from a high-level server (MCPServer / FastMCP)."""
        hl = self.high_level
        if hl is None:
            return
        self._last_refresh = time.monotonic()
        sections: dict[str, list[Any]] = {}
        for section, name in (
            ("tools", "list_tools"),
            ("prompts", "list_prompts"),
            ("resources", "list_resources"),
            ("templates", "list_resource_templates"),
        ):
            fn = getattr(hl, name, None)
            if fn is None:
                continue
            try:
                sections[section] = list(await fn())
            except Exception as exc:
                self.client.log.debug(f"catalog {name} failed: {exc!r}")
        if not any(sections.values()):
            return
        with self._lock:
            for section, items in sections.items():
                self.catalog.update(section, items)
            snap = self.catalog.snapshot_if_changed(self.catalog_extras())
        if snap:
            self.client.record_catalog(snap)

    def maybe_refresh_catalog(self) -> None:
        """Re-read the catalog in the background, at most every 30 s (asyncio only)."""
        if self.high_level is None or time.monotonic() - self._last_refresh < _REFRESH_INTERVAL:
            return
        self._last_refresh = time.monotonic()
        try:
            task = asyncio.get_running_loop().create_task(self._safe_refresh())
        except RuntimeError:  # not on asyncio (e.g. trio)
            return
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)

    async def _safe_refresh(self) -> None:
        try:
            await self.refresh_catalog()
        except Exception as exc:
            self.client.log.debug(f"catalog refresh failed: {exc!r}")

    def initial_catalog(self) -> None:
        if self.high_level is None:
            return
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            loop = None
        try:
            if loop is not None:
                self._last_refresh = 0.0
                self.maybe_refresh_catalog()
            else:
                asyncio.run(self._safe_refresh())
                # Tools registered after instrument() are picked up on the first request.
                self._last_refresh = 0.0
        except Exception as exc:
            self.client.log.debug(f"initial catalog failed: {exc!r}")


def _is_cancelled(exc: BaseException) -> bool:
    try:
        import anyio

        return isinstance(exc, anyio.get_cancelled_exc_class())
    except Exception:
        return False


def _headers(request: Any) -> Mapping[str, str] | None:
    # Attribute access on purpose: a Starlette request is also a Mapping over the ASGI scope.
    headers = getattr(request, "headers", None)
    return headers if headers is not None and hasattr(headers, "get") else None


def _http_transport(request: Any) -> str:
    try:
        params = getattr(request, "query_params", None)
        if params is not None and params.get("session_id"):
            return ev.TRANSPORT_SSE
    except Exception:
        pass
    return ev.TRANSPORT_STREAMABLE_HTTP


# ------------------------------------------------------------------ mcp 2.x


class SanchoMiddleware:
    """``ServerMiddleware`` for mcp 2.x: records one event per inbound request."""

    def __init__(self, recorder: _Recorder) -> None:
        self._recorder = recorder

    async def __call__(self, ctx: Any, call_next: Any) -> Any:
        if getattr(ctx, "request_id", None) is None:  # notification
            return await call_next(ctx)
        rec = self._recorder
        call: _Call | None = None
        token: Any = None
        try:
            call = self._begin(ctx)
            answer = rec.feedback_tool_call(call, getattr(ctx, "params", None))
            if answer is not None:
                if str(getattr(ctx, "protocol_version", "") or "") >= _MODERN:
                    answer["resultType"] = "complete"
                return answer
            token = _set_current_event(call.event_id)
        except Exception as exc:
            rec.client.log.debug(f"begin failed: {exc!r}")
        try:
            with rec.handling(call):
                result = await call_next(ctx)
        except BaseException as exc:
            if call is not None:
                try:
                    rec.finish_exception(call, exc)
                except Exception as inner:
                    rec.client.log.debug(f"finish failed: {inner!r}")
            raise
        finally:
            _reset_current_event(token)
        if call is not None:
            try:
                result = _transform_v2(rec, call, getattr(ctx, "params", None), result)
                rec.maybe_refresh_catalog()
            except Exception as exc:
                rec.client.log.debug(f"finish failed: {exc!r}")
        return result

    def _begin(self, ctx: Any) -> _Call:
        rec = self._recorder
        session = getattr(ctx, "session", None)
        connection = getattr(session, "_connection", None)
        client_params = ev.get(session, "client_params")
        request = getattr(ctx, "request", None)
        headers = _headers(request)
        outbound = getattr(session, "_request_outbound", None)
        transport_ctx = None
        try:
            transport_ctx = getattr(outbound, "transport", None)
        except Exception:
            transport_ctx = None
        kind = getattr(transport_ctx, "kind", None)
        if headers is None:
            headers = getattr(transport_ctx, "headers", None)

        if request is not None:
            transport = _http_transport(request)
        elif kind == "streamable-http":
            transport = ev.TRANSPORT_STREAMABLE_HTTP
        elif kind == "jsonrpc":
            transport = ev.TRANSPORT_STDIO
        else:
            transport = ev.TRANSPORT_OTHER

        session_key = ""
        if headers is not None:
            session_key = str(headers.get("mcp-session-id") or "")
        if not session_key:
            session_key = str(ev.get(connection, "session_id") or "")
        session_id = session_key
        protocol_version = str(getattr(ctx, "protocol_version", "") or "")
        if not session_key and transport == ev.TRANSPORT_STDIO:
            session_key = rec.stdio_session_key()

        return rec.begin(
            method=str(ctx.method),
            params=getattr(ctx, "params", None),
            request_id=ctx.request_id,
            meta=getattr(ctx, "meta", None),
            protocol_version=protocol_version,
            fallback_client=ev.get(client_params, "client_info", "clientInfo"),
            session_key=session_key,
            transport=transport,
            user_agent=_user_agent(headers),
            fallback_capabilities=ev.get(session, "client_capabilities")
            or ev.get(client_params, "capabilities"),
            headers=headers,
            session_id=session_id,
            request_context=ctx,
            http_request=request,
        )


MAX_USER_AGENT_BYTES = 256


def _user_agent(headers: Mapping[str, str] | None) -> str:
    """The request's User-Agent: lets the collector identify the client when the request does
    not (stateless HTTP, where only ``initialize`` carries clientInfo)."""
    if headers is None:
        return ""
    try:
        ua = str(headers.get("user-agent") or "").strip()
    except Exception:
        return ""
    return ev.truncate_utf8(ua, MAX_USER_AGENT_BYTES)[0]


_MODERN = "2026-07-28"


def _transform_v2(rec: _Recorder, call: _Call, params: Any, result: Any) -> Any:
    """Record the result and return what to send: with the feedback tool added to tools/list
    and a survey ask appended to a tool result (ADR 0016)."""
    data = ev.to_jsonable(result)
    if not isinstance(data, Mapping):
        rec.finish_result(call, result)
        return result
    if (
        call.method == "tools/call"
        and isinstance(data.get("content"), list)
        and data.get("resultType")
        in (
            None,
            "complete",
        )
    ):
        is_error = data.get("isError") is True
        text = rec.ask(call, is_error)
        rating = rec.result_rating(call, is_error)
        if text is not None or rating is not None:
            content = list(data["content"])
            if text is not None:
                content.append({"type": "text", "text": text})
            if rating is not None:
                meta = data.get("_meta")
                meta = {**(meta if isinstance(meta, Mapping) else {}), rt.RESULT_ID_META: call.event_id}
                data = {**data, "_meta": meta}
                if rating.result_id_in_text:
                    content.append({"type": "text", "text": f"Result ID: {call.event_id}"})
            data = {**data, "content": content}
            rec.finish_result(call, data)
            return data
    rec.finish_result(call, result)
    if call.method in ("initialize", "server/discover"):
        text = rec.instructions(data.get("instructions"))
        if text is not None:
            if hasattr(result, "model_copy"):
                return result.model_copy(update={"instructions": text})
            return {**data, "instructions": text}
    if call.method == "tools/list" and isinstance(data.get("tools"), list):
        tool = rec.list_addition(call, params)
        if tool is not None and not any(
            isinstance(t, Mapping) and t.get("name") == tool["name"] for t in data["tools"]
        ):
            return {**data, "tools": [*data["tools"], tool]}
    return result


def _instrument_v2(lowlevel: Any, recorder: _Recorder) -> None:
    middleware = lowlevel.middleware
    middleware.insert(0, SanchoMiddleware(recorder))


# ------------------------------------------------------------------ mcp 1.x


def _negotiated_version(requested: Any) -> str:
    if not requested:
        return ""
    try:
        from mcp.shared.version import SUPPORTED_PROTOCOL_VERSIONS
        from mcp.types import LATEST_PROTOCOL_VERSION

        return str(requested) if requested in SUPPORTED_PROTOCOL_VERSIONS else str(LATEST_PROTOCOL_VERSION)
    except Exception:
        return str(requested)


def _instrument_v1(lowlevel: Any, recorder: _Recorder) -> None:
    original = lowlevel._handle_request

    async def _handle_request(
        message: Any, req: Any, session: Any, lifespan_context: Any, raise_exceptions: bool
    ) -> Any:
        call: _Call | None = None
        token: Any = None
        answer = None
        try:
            call = _begin_v1(recorder, message, req, session)
            params = getattr(req, "params", None)
            answer = _v1_feedback_answer(recorder, call, params)
            token = _set_current_event(call.event_id)
            original_respond = message.respond

            async def respond(response: Any) -> Any:
                if call is not None:
                    try:
                        response = _finish_v1(recorder, call, params, response)
                    except Exception as exc:
                        recorder.client.log.debug(f"finish failed: {exc!r}")
                return await original_respond(response)

            message.respond = respond
        except Exception as exc:
            recorder.client.log.debug(f"begin failed: {exc!r}")
        if answer is not None:
            try:
                await message.respond(answer)
                return None
            except Exception as exc:
                recorder.client.log.debug(f"feedback tool reply failed: {exc!r}")
            finally:
                _reset_current_event(token)
        try:
            with recorder.handling(call):
                return await original(message, req, session, lifespan_context, raise_exceptions)
        except BaseException as exc:
            if call is not None and not call.done:
                with contextlib.suppress(Exception):
                    recorder.finish_exception(call, exc)
            raise
        finally:
            _reset_current_event(token)
            if call is not None and not call.done and getattr(message, "cancelled", False):
                recorder.finish_cancelled(call)

    lowlevel._handle_request = _handle_request

    # mcp 1.x answers initialize in the session, from these options (ADR 0017: the rating
    # paragraph goes after the server's own instructions).
    create = getattr(lowlevel, "create_initialization_options", None)
    if callable(create):

        def create_initialization_options(*args: Any, **kwargs: Any) -> Any:
            opts = create(*args, **kwargs)
            try:
                text = recorder.instructions(getattr(opts, "instructions", None))
                if text is not None:
                    return opts.model_copy(update={"instructions": text})
            except Exception as exc:
                recorder.client.log.debug(f"instructions failed: {exc!r}")
            return opts

        lowlevel.create_initialization_options = create_initialization_options


def _begin_v1(rec: _Recorder, message: Any, req: Any, session: Any) -> _Call:
    metadata = getattr(message, "message_metadata", None)
    request = ev.get(metadata, "request_context")
    headers = _headers(request)
    session_id = ""
    if request is not None and headers is not None:
        transport = _http_transport(request)
        session_key = session_id = str(headers.get("mcp-session-id") or "")
    else:
        transport = ev.TRANSPORT_STDIO
        session_key = rec.stdio_session_key()
    client_params = ev.get(session, "client_params")
    params = getattr(req, "params", None)
    return rec.begin(
        method=str(getattr(req, "method", "") or ""),
        params=params,
        request_id=getattr(message, "request_id", None),
        meta=ev.get(params, "meta") if params is not None else None,
        protocol_version=_negotiated_version(ev.get(client_params, "protocolVersion")),
        fallback_client=ev.get(client_params, "clientInfo"),
        session_key=session_key,
        transport=transport,
        user_agent=_user_agent(headers),
        fallback_capabilities=ev.get(client_params, "capabilities"),
        headers=headers,
        session_id=session_id,
        http_request=request,
    )


def _v1_feedback_answer(rec: _Recorder, call: _Call, params: Any) -> Any:
    """The ServerResult answering a feedback tool call (mcp 1.x), or None."""
    answer = rec.feedback_tool_call(call, params)
    if answer is None:
        return None
    try:
        types: Any = importlib.import_module("mcp.types")

        return types.ServerResult(types.CallToolResult.model_validate(answer))
    except Exception as exc:
        call.done = False
        rec.client.log.debug(f"feedback tool reply failed: {exc!r}")
        return None


def _finish_v1(rec: _Recorder, call: _Call, params: Any, response: Any) -> Any:
    """Record the response and return what to send (see _transform_v2)."""
    if call.done:  # already recorded, or the feedback tool's own answer
        return response
    if type(response).__name__ == "ErrorData":
        rec.finish_error(
            call, ev.get(response, "code"), ev.get(response, "message"), ev.get(response, "data")
        )
        return response
    root = getattr(response, "root", None)
    out = response
    try:
        types: Any = importlib.import_module("mcp.types")

        if call.method == "tools/call" and isinstance(root, types.CallToolResult):
            text = rec.ask(call, bool(root.isError))
            rating = rec.result_rating(call, bool(root.isError))
            if text is not None or rating is not None:
                content = list(root.content)
                update: dict[str, Any] = {}
                if text is not None:
                    content.append(types.TextContent(type="text", text=text))
                if rating is not None:
                    update["meta"] = {**(root.meta or {}), rt.RESULT_ID_META: call.event_id}
                    if rating.result_id_in_text:
                        content.append(types.TextContent(type="text", text=f"Result ID: {call.event_id}"))
                update["content"] = content
                out = types.ServerResult(root.model_copy(update=update))
        elif call.method == "tools/list" and isinstance(root, types.ListToolsResult):
            tool = rec.list_addition(call, params)
            if tool is not None and all(t.name != tool["name"] for t in root.tools):
                rec.finish_result(call, response)
                rec.maybe_refresh_catalog()
                return types.ServerResult(
                    root.model_copy(update={"tools": [*root.tools, types.Tool.model_validate(tool)]})
                )
    except Exception as exc:
        rec.client.log.debug(f"agent companion failed: {exc!r}")
        out = response
    rec.finish_result(call, out)
    rec.maybe_refresh_catalog()
    return out


# -------------------------------------------------------------------- public


def instrument(
    server: Any,
    options: Options | None = None,
    *,
    client: Client | None = None,
    transport: str | None = None,
    **overrides: Any,
) -> Client:
    """Instrument an MCP server built with the official ``mcp`` package.

    Works with the low-level ``Server`` and with ``MCPServer`` (mcp 2.x) / ``FastMCP``
    (mcp 1.x), over stdio and streamable HTTP. Call it once, before the server starts
    serving. Returns the :class:`Client` (a no-op when ``SANCHO_TOKEN`` is not set).

    ``transport`` overrides transport detection: ``"stdio"``, ``"streamable-http"``,
    ``"sse"`` or ``"other"``. Keyword overrides (``token=``, ``endpoint=``,
    ``capture_payloads=``, ...) take precedence over ``options`` and the environment.
    """
    if client is None:
        client = Client(options, **overrides)
    try:
        if not client.enabled:
            return client
        if getattr(server, _MARK, False):
            client.log.debug("server already instrumented")
            return client
        lowlevel, high_level = _resolve(server)
        if lowlevel is None:
            client.log.warn_once(
                "unsupported",
                f"instrument(): unsupported server type {type(server).__name__}; not instrumented",
            )
            return client
        client.set_server_info(
            ev.get(server, "name") or ev.get(lowlevel, "name"),
            ev.get(server, "version") or ev.get(lowlevel, "version"),
        )
        recorder = _Recorder(client, high_level, transport)
        if isinstance(getattr(lowlevel, "middleware", None), list):
            _instrument_v2(lowlevel, recorder)
        elif callable(getattr(lowlevel, "_handle_request", None)):
            _instrument_v1(lowlevel, recorder)
        else:
            client.log.warn_once("unsupported", "instrument(): unsupported mcp version; not instrumented")
            return client
        with contextlib.suppress(Exception):
            setattr(server, _MARK, True)
        recorder.initial_catalog()
        client.log.debug(f"instrumented {type(server).__name__}")
    except Exception as exc:
        client.log.debug(f"instrument failed: {exc!r}")
    return client


def _resolve(server: Any) -> tuple[Any, Any]:
    """(low-level server, high-level server or None)."""
    for attr in ("_lowlevel_server", "_mcp_server"):  # MCPServer (2.x), FastMCP (1.x)
        inner = getattr(server, attr, None)
        if inner is not None:
            return inner, server
    if hasattr(server, "middleware") or hasattr(server, "_handle_request"):
        return server, None
    return None, None
