"""Batching exporter: a bounded queue drained by one daemon thread over plain HTTP.

The request path only appends to a deque. All network I/O happens on a daemon thread, so
recording never blocks a request and never keeps the process alive at exit.
"""

from __future__ import annotations

import atexit
import contextlib
import contextvars
import json
import random
import threading
import time
import urllib.error
import urllib.request
import uuid
import weakref
from collections import OrderedDict, deque
from collections.abc import Mapping
from typing import Any

from ._companion import ATTR_CEILING, ATTR_REVISION, CompanionState, Surveys, tool_hash
from ._config import Logger, Options, Resolved, resolve
from ._events import truncate_utf8
from ._rating import Rating, effective_rating
from ._version import __version__

EXPORT_PATH = "/sancho.collector.v1.CollectorService/Export"
EXPORT_FEEDBACK_PATH = "/sancho.collector.v1.CollectorService/ExportFeedback"
COMPANION_PATH = "/sancho.collector.v1.CollectorService/GetCompanionConfig"
_COMPANION_POLL_MIN = 60.0
_COMPANION_POLL_MAX = 3600.0
_COMPANION_RETRY = 300.0
SDK_NAME = "sancho-python"
SDK_LANGUAGE = "python"

_RETRYABLE_CODES = {"unavailable", "resource_exhausted"}
_RETRYABLE_HTTP = {429, 502, 503, 504}
_MAX_CATALOGS_PER_BATCH = 5
_BACKOFF_BASE = 0.5
_BACKOFF_MAX = 30.0

# Feedback (ADR 0015).
_MAX_FEEDBACK_QUEUE = 1000
_MAX_FEEDBACK_PER_BATCH = 1000
_MAX_RECENT_EVENTS = 10_000
_MAX_RATED = 10_000
_MAX_REASON_BYTES = 1024
_MAX_TARGET_BYTES = 512
_MAX_SHORT_BYTES = 256
_MAX_ATTRIBUTES = 32
_MAX_ATTR_KEY_BYTES = 64
_MAX_ATTR_VALUE_BYTES = 256
_RATINGS = {
    "positive": "FEEDBACK_RATING_POSITIVE",
    "negative": "FEEDBACK_RATING_NEGATIVE",
    "feedback_rating_positive": "FEEDBACK_RATING_POSITIVE",
    "feedback_rating_negative": "FEEDBACK_RATING_NEGATIVE",
}

_current_event: contextvars.ContextVar[str | None] = contextvars.ContextVar(
    "sancho_observer_event_id", default=None
)


def current_event_id() -> str | None:
    """The ``eventId`` Sancho records for the MCP request being handled, or None outside of an
    instrumented request (or when the SDK is disabled). Pass it to :func:`feedback`, or return
    it to your UI (e.g. in a tool result's ``_meta``) so it can be rated later."""
    return _current_event.get()


def _set_current_event(event_id: str) -> contextvars.Token[str | None]:
    return _current_event.set(event_id)


def _reset_current_event(token: contextvars.Token[str | None] | None) -> None:
    if token is not None:
        with contextlib.suppress(Exception):  # reset from another context: ValueError
            _current_event.reset(token)


class _Result:
    __slots__ = ("backoff", "kind", "message", "unimplemented")

    def __init__(
        self, kind: str, backoff: float = 0.0, message: str = "", unimplemented: bool = False
    ) -> None:
        # kind: ok | retry | drop | stop
        self.kind = kind
        self.backoff = backoff
        self.message = message
        self.unimplemented = unimplemented


class _Recent:
    """What feedback needs to know about a recorded event."""

    __slots__ = ("request_id", "session_key", "target")

    def __init__(self, target: str, session_key: str, request_id: str) -> None:
        self.target = target
        self.session_key = session_key
        self.request_id = request_id


class Client:
    """Low-level client: queue events and catalog snapshots, export them in batches.

    Use :func:`sancho_observer.instrument` for MCP servers; use this class directly to record
    events from a custom integration. Without a token (or endpoint) every method is a cheap
    no-op: no thread is started and nothing is sent.
    """

    def __init__(self, options: Options | None = None, **overrides: Any) -> None:
        if overrides:
            base = options or Options()
            options = Options(**{**base.__dict__, **overrides})
        self.config: Resolved = resolve(options)
        self.log = Logger(self.config.debug)
        self.instance_id = uuid.uuid4().hex
        self._server_name = self.config.server_name or ""
        self._server_version = self.config.server_version or ""
        self._events: deque[dict[str, Any]] = deque(maxlen=self.config.max_queue_size)
        self._catalogs: deque[dict[str, Any]] = deque(maxlen=_MAX_CATALOGS_PER_BATCH)
        self._feedback: deque[dict[str, Any]] = deque(maxlen=_MAX_FEEDBACK_QUEUE)
        self._recent: OrderedDict[str, _Recent] = OrderedDict()
        self._recent_by_request: dict[str, list[str]] = {}
        self._recent_lock = threading.Lock()
        self._cond = threading.Condition()
        self._thread: threading.Thread | None = None
        self._stopped = False  # unauthenticated or shut down: drop everything
        self._closing = False
        self._flush_waiters = 0
        self._inflight = False
        self._dropped = 0
        self.enabled = self.config.enabled
        # Agent companion (ADR 0016).
        self.companion = CompanionState(0, {}, self.config.capture_payloads, self.config.surveys)
        self.surveys = Surveys()
        self._catalog_hash = ""
        self._tool_hashes: dict[str, str] = {}
        self._server_tools: set[str] = set()  # tool names the server itself offers
        # Built-in result rating (ADR 0017): results rated, one rating per event and source.
        self._rated: OrderedDict[str, None] = OrderedDict()
        self._rated_lock = threading.Lock()
        self._companion_wake = threading.Event()
        self._companion_force = False
        self._companion_thread: threading.Thread | None = None
        if self.config.token and not self.config.endpoint:
            self.log.warn_once(
                "no-endpoint", "SANCHO_TOKEN is set but SANCHO_ENDPOINT is not; telemetry is disabled"
            )
        if self.enabled:
            self.log.debug(f"enabled, endpoint={self.config.endpoint}")
            _enabled_clients.add(self)
            if self.config.remote_config:
                # The thread holds the client weakly, so an abandoned client can be collected.
                self._companion_thread = threading.Thread(
                    target=_companion_loop,
                    args=(weakref.ref(self), self._companion_wake),
                    name="sancho-companion",
                    daemon=True,
                )
                self._companion_thread.start()

    # ----------------------------------------------------------------- identity

    def set_server_info(self, name: str | None, version: str | None) -> None:
        """Server identity reported with every batch. Explicit options and env vars win."""
        if not self.config.server_name and name:
            self._server_name = str(name)
        if not self.config.server_version and version and str(version) != self._server_version:
            self._server_version = str(version)
            # Campaigns can target server versions: fetch the settings for this one.
            self._companion_force = True
            self._companion_wake.set()

    def resource(self) -> dict[str, Any]:
        res: dict[str, Any] = {
            "sdkName": SDK_NAME,
            "sdkVersion": __version__,
            "sdkLanguage": SDK_LANGUAGE,
            "serverName": self._server_name,
            "serverVersion": self._server_version,
            "instanceId": self.instance_id,
        }
        attrs = {str(k): str(v) for k, v in self.config.attributes.items()}
        if self.config.remote_config:
            state = self.companion
            attrs[ATTR_REVISION] = str(state.revision)
            if state.blocked:
                attrs[ATTR_CEILING] = ",".join(state.blocked)
        if attrs:
            res["attributes"] = attrs
        return res

    # ------------------------------------------------------------------ record

    def record(self, event: Mapping[str, Any]) -> None:
        """Queue one McpEvent (JSON form, camelCase keys). Fills ``eventId`` and
        ``startTimeUnixNano`` when missing. Never raises."""
        if not self.enabled or self._stopped:
            return
        try:
            ev = dict(event)
            ev.setdefault("eventId", str(uuid.uuid4()))
            ev.setdefault("startTimeUnixNano", str(time.time_ns()))
            for key in ("startTimeUnixNano", "durationUs"):
                if key in ev:
                    ev[key] = str(int(ev[key]))
            request_id = ev.get("jsonrpcRequestId")
            self._remember(
                str(ev["eventId"]),
                str(ev.get("target") or ""),
                str(ev.get("sessionKey") or ""),
                request_id,
            )
            with self._cond:
                if len(self._events) == self._events.maxlen:
                    self._dropped += 1
                self._events.append(ev)
                self._ensure_thread()
                if len(self._events) >= self.config.batch_size:
                    self._cond.notify_all()
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"record failed: {exc!r}")

    def record_catalog(self, snapshot: Mapping[str, Any]) -> None:
        """Queue a CatalogSnapshot (JSON form). Never raises."""
        if not self.enabled or self._stopped:
            return
        try:
            snapshot = dict(snapshot)
            tools = snapshot.get("tools") or []
            own = snapshot.pop("_serverTools", None)
            self._server_tools = (
                set(own)
                if isinstance(own, (list, set, tuple))
                else {str(t.get("name")) for t in tools if isinstance(t, Mapping) and t.get("name")}
            )
            self._tool_hashes = {
                str(t.get("name")): tool_hash(t) for t in tools if isinstance(t, Mapping) and t.get("name")
            }
            self._catalog_hash = str(snapshot.get("hash") or "")
            if not self.companion.catalog():
                return
            with self._cond:
                self._catalogs.append(snapshot)
                self._ensure_thread()
                self._cond.notify_all()
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"record_catalog failed: {exc!r}")

    # ---------------------------------------------------------------- feedback

    def feedback(
        self,
        *,
        rating: str,
        event_id: str | None = None,
        request_id: str | int | None = None,
        session_key: str | None = None,
        target: str | None = None,
        reason: str | None = None,
        attributes: Mapping[str, str] | None = None,
    ) -> str | None:
        """Queue outcome feedback for a request (ADR 0015) and return its feedback id.

        ``rating`` is ``"positive"`` or ``"negative"``. Name the rated request by ``event_id``
        (see :func:`current_event_id`) or by its JSON-RPC ``request_id`` (optionally with
        ``session_key``); ``target``, ``session_key`` are filled from the recorded event when
        known. Do not put personal data in ``reason``. Never raises; returns None when the
        feedback is dropped (SDK disabled, invalid rating, ...)."""
        if not self.enabled or self._stopped or self._closing:
            return None
        try:
            wire_rating = _rating(rating)
            if wire_rating is None:
                self.log.debug(f"feedback dropped: invalid rating {rating!r}")
                return None
            feedback_id = str(uuid.uuid4())
            item: dict[str, Any] = {"feedbackId": feedback_id, "timeUnixNano": str(time.time_ns())}
            target_s = _short(target, _MAX_TARGET_BYTES)
            session_s = _short(session_key, _MAX_SHORT_BYTES)
            request_s = _short(request_id, _MAX_SHORT_BYTES)
            event_s = str(event_id).strip() if event_id is not None else ""
            with self._recent_lock:
                if event_s:
                    known = self._recent.get(event_s)
                elif request_s:
                    event_s, known = self._find_by_request(request_s, session_s)
                else:
                    known = None
            if known is not None:
                target_s = target_s or known.target
                session_s = session_s or known.session_key
            if event_s:
                item["eventId"] = event_s
            if request_s:
                item["jsonrpcRequestId"] = request_s
            if session_s:
                item["sessionKey"] = session_s
            if target_s:
                item["target"] = target_s
            item["rating"] = wire_rating
            if reason is not None:
                text = truncate_utf8(str(reason).strip(), _MAX_REASON_BYTES)[0]
                if text:
                    item["reason"] = text
            attrs = _attributes(attributes)
            if attrs:
                item["attributes"] = attrs
            with self._cond:
                if self._stopped or self._closing:
                    return None
                if len(self._feedback) == self._feedback.maxlen:
                    self.log.debug("feedback queue full; dropped the oldest")
                self._feedback.append(item)
                self._ensure_thread()
            return feedback_id
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"feedback failed: {exc!r}")
            return None

    def hashes(self, tool: str) -> tuple[str, str]:
        """(catalog hash, tool definition hash) of the newest catalog; empty when unknown."""
        return self._catalog_hash, ("" if tool == "*" else self._tool_hashes.get(tool, ""))

    def server_has_tool(self, name: str) -> bool:
        return name in self._server_tools

    def rating(self) -> Rating | None:
        """The result rating in effect now (ADR 0017): the Sancho settings, else the code
        option. Off when the server has a tool of that name itself."""
        state = self.companion
        r = effective_rating(state.result_rating(), self.config.rating, state.surveys_allowed)
        if r is None or self.server_has_tool(r.tool_name):
            return None
        return r

    def rate(self, rating: Mapping[str, Any], session_key: str, client: Mapping[str, str] | None) -> bool:
        """Queue a rating from the rating tool; False when this result was already rated from
        the same source (one rating per event and source)."""
        attr = "view" if rating.get("fromView") else "agent"
        key = f"{rating['eventId']}|{attr}"
        with self._rated_lock:
            if key in self._rated:
                return False
            self._rated[key] = None
            while len(self._rated) > _MAX_RATED:
                self._rated.popitem(last=False)
        item: dict[str, Any] = {
            "feedbackId": str(uuid.uuid4()),
            "timeUnixNano": str(time.time_ns()),
            "eventId": rating["eventId"],
            "rating": f"FEEDBACK_RATING_{str(rating['rating']).upper()}",
            "attributes": {"source": attr},
            "source": "FEEDBACK_SOURCE_SDK_API" if attr == "view" else "FEEDBACK_SOURCE_AGENT_TOOL",
        }
        if rating.get("reason"):
            item["reason"] = rating["reason"]
        with self._recent_lock:
            known = self._recent.get(rating["eventId"])
        if known is not None:
            item["target"] = known.target
            if known.session_key:
                item["sessionKey"] = known.session_key
        elif session_key:
            item["sessionKey"] = session_key
        if client:
            item["client"] = dict(client)
        catalog_hash, tool_h = self.hashes(item.get("target", ""))
        if catalog_hash:
            item["catalogHash"] = catalog_hash
        if tool_h:
            item["toolHash"] = tool_h
        self.queue_feedback(item)
        return True

    def queue_feedback(self, item: dict[str, Any]) -> None:
        """Queue feedback built by the agent companion (wire form). Never raises."""
        if not self.enabled or self._stopped or self._closing:
            return
        try:
            event_id = str(item.get("eventId") or "")
            if event_id and not item.get("target"):
                with self._recent_lock:
                    known = self._recent.get(event_id)
                if known is not None:
                    item["target"] = known.target
            with self._cond:
                self._feedback.append(item)
                self._ensure_thread()
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"queue_feedback failed: {exc!r}")

    # ------------------------------------------------------- agent companion

    def refresh_companion(self) -> float | None:
        """Fetch the agent companion settings once. Returns the seconds until the next poll, or
        None when the collector has no settings to offer. Never raises."""
        force, self._companion_force = self._companion_force, False
        known = 0 if force else self.companion.revision
        body = json.dumps({"resource": self.resource(), "knownRevision": str(known)}).encode("utf-8")
        req = urllib.request.Request(
            (self.config.endpoint or "") + COMPANION_PATH,
            data=body,
            method="POST",
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {self.config.token}",
                "User-Agent": f"{SDK_NAME}/{__version__}",
                "Connect-Protocol-Version": "1",
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=self.config.request_timeout) as resp:
                data = _json(resp.read())
        except urllib.error.HTTPError as err:
            try:
                code = str(_json(err.read()).get("code") or "")
            except Exception:
                code = ""
            if code in ("unimplemented", "unauthenticated", "permission_denied") or err.code in (
                401,
                403,
                404,
            ):
                self.log.debug("the collector has no agent companion settings; using local options only")
                return None
            self.log.debug(f"companion settings fetch failed: HTTP {err.code} {code}")
            return _COMPANION_RETRY
        except Exception as exc:
            self.log.debug(f"companion settings fetch failed: {exc!r}")
            return _COMPANION_RETRY
        if not data.get("notModified"):
            try:
                revision = int(data.get("revision") or 0)
            except (TypeError, ValueError):
                revision = 0
            config = data.get("config") if isinstance(data.get("config"), Mapping) else {}
            self.companion = CompanionState(
                revision, config, self.config.capture_payloads, self.config.surveys
            )
            self.log.debug(f"applied companion settings revision {revision}")
        poll = _as_float(data.get("pollAfterMs")) / 1000.0
        return min(max(poll, _COMPANION_POLL_MIN), _COMPANION_POLL_MAX) if poll else _COMPANION_RETRY

    def _remember(self, event_id: str, target: str, session_key: str, request_id: Any) -> None:
        """Index a recorded event for feedback (bounded: the most recent 10,000)."""
        if not self.enabled or not event_id:
            return
        try:
            rid = "" if request_id is None else str(request_id)
            with self._recent_lock:
                old = self._recent.pop(event_id, None)
                if old is not None:
                    self._forget_request(event_id, old)
                self._recent[event_id] = _Recent(target, session_key, rid)
                if rid:
                    self._recent_by_request.setdefault(rid, []).append(event_id)
                while len(self._recent) > _MAX_RECENT_EVENTS:
                    evicted_id, evicted = self._recent.popitem(last=False)
                    self._forget_request(evicted_id, evicted)
            _remember_event_client(event_id, self)
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"remember failed: {exc!r}")

    def _forget_request(self, event_id: str, entry: _Recent) -> None:
        # Caller holds self._recent_lock.
        ids = self._recent_by_request.get(entry.request_id)
        if ids is None:
            return
        with contextlib.suppress(ValueError):
            ids.remove(event_id)
        if not ids:
            del self._recent_by_request[entry.request_id]

    def _find_by_request(self, request_id: str, session_key: str) -> tuple[str, _Recent | None]:
        # Caller holds self._recent_lock.
        ids = self._recent_by_request.get(request_id, [])
        if session_key:
            for event_id in reversed(ids):
                entry = self._recent[event_id]
                if entry.session_key == session_key:
                    return event_id, entry
            return "", None
        if len(ids) == 1:
            return ids[0], self._recent[ids[0]]
        return "", None  # unknown or ambiguous: sent unlinked

    # ------------------------------------------------------------ flush / stop

    def flush(self, timeout: float = 5.0) -> bool:
        """Block until everything queued so far has been sent (or dropped), at most
        ``timeout`` seconds. Returns True when the queue drained. Do not call it from an
        event loop thread you care about: it blocks."""
        if not self.enabled or self._thread is None:
            return True
        deadline = time.monotonic() + max(0.0, timeout)
        with self._cond:
            self._flush_waiters += 1
            self._cond.notify_all()
            try:
                while self._pending() and not self._stopped:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0 or self._thread is None or not self._thread.is_alive():
                        return False
                    self._cond.wait(remaining)
                return True
            finally:
                self._flush_waiters -= 1

    def shutdown(self, timeout: float = 5.0) -> None:
        """Flush best-effort and stop the sender thread. Safe to call more than once."""
        try:
            if self._thread is not None and not self._closing:
                self.flush(timeout)
            with self._cond:
                self._closing = True
                self._cond.notify_all()
            self._companion_wake.set()
            thread = self._thread
            if thread is not None and thread is not threading.current_thread():
                thread.join(min(timeout, 0.5))
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"shutdown failed: {exc!r}")

    @property
    def dropped_events(self) -> int:
        """Events dropped because the queue was full."""
        return self._dropped

    # --------------------------------------------------------------- internals

    def _pending(self) -> bool:
        return bool(self._events or self._catalogs or self._feedback or self._inflight)

    def _ensure_thread(self) -> None:
        # Caller holds self._cond.
        if self._thread is not None or self._closing:
            return
        thread = threading.Thread(target=self._run, name="sancho-exporter", daemon=True)
        self._thread = thread
        thread.start()
        _register_atexit(self)

    def _take_batch(self) -> dict[str, Any] | None:
        # Caller holds self._cond.
        if not self._events and not self._catalogs:
            return None
        events = [self._events.popleft() for _ in range(min(len(self._events), self.config.max_batch_size))]
        catalogs = list(self._catalogs)
        self._catalogs.clear()
        body: dict[str, Any] = {"resource": self.resource()}
        if events:
            body["events"] = events
        if catalogs:
            body["catalogs"] = catalogs
        return body

    def _take_feedback(self) -> dict[str, Any] | None:
        # Caller holds self._cond.
        if not self._feedback:
            return None
        n = min(len(self._feedback), _MAX_FEEDBACK_PER_BATCH)
        return {"resource": self.resource(), "feedback": [self._feedback.popleft() for _ in range(n)]}

    def _run(self) -> None:
        cfg = self.config
        next_flush = time.monotonic() + cfg.flush_interval
        try:
            while True:
                with self._cond:
                    while not (
                        self._closing
                        or self._stopped
                        or self._catalogs
                        or (self._flush_waiters and (self._events or self._feedback))
                        or len(self._events) >= cfg.batch_size
                        or ((self._events or self._feedback) and time.monotonic() >= next_flush)
                    ):
                        queued = self._events or self._feedback
                        wait = next_flush - time.monotonic() if queued else cfg.flush_interval
                        self._cond.wait(max(0.01, wait))
                    if self._stopped:
                        self._events.clear()
                        self._catalogs.clear()
                        self._feedback.clear()
                        self._cond.notify_all()
                        return
                    batch = self._take_batch()
                    feedback = self._take_feedback()
                    if batch is None and feedback is None:
                        self._cond.notify_all()
                        if self._closing:
                            return
                        next_flush = time.monotonic() + cfg.flush_interval
                        continue
                    self._inflight = True
                try:
                    pause = self._deliver(batch) if batch is not None else 0.0
                    if feedback is not None and not self._stopped:
                        pause = max(pause, self._deliver_feedback(feedback))
                finally:
                    with self._cond:
                        self._inflight = False
                        self._cond.notify_all()
                next_flush = time.monotonic() + cfg.flush_interval
                if pause > 0 and not self._closing:
                    self._sleep(pause)
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"exporter stopped: {exc!r}")
        finally:
            with self._cond:
                self._inflight = False
                self._cond.notify_all()

    def _sleep(self, seconds: float) -> None:
        deadline = time.monotonic() + seconds
        with self._cond:
            while not (self._closing or self._stopped):
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return
                self._cond.wait(remaining)

    def _deliver(self, batch: dict[str, Any]) -> float:
        """Send one batch, retrying it (same eventIds) on transient failures.
        Returns the pause the server asked for before the next export."""
        n = len(batch.get("events", ()))
        return self._send(
            EXPORT_PATH,
            batch,
            "rejectedEvents",
            f"{n} events, {len(batch.get('catalogs', ()))} catalogs",
            f"batch of {n} events",
        )

    def _deliver_feedback(self, batch: dict[str, Any]) -> float:
        """Send one ExportFeedback request (same feedbackIds on retry)."""
        n = len(batch.get("feedback", ()))
        return self._send(EXPORT_FEEDBACK_PATH, batch, "rejectedFeedback", f"{n} feedback", f"{n} feedback")

    def _send(self, path: str, batch: dict[str, Any], rejected_key: str, done: str, what: str) -> float:
        body = json.dumps(batch, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
        for attempt in range(1, self.config.max_attempts + 1):
            result = self._post(path, body, rejected_key)
            if result.kind == "ok":
                self.log.debug(f"exported {done}")
                return result.backoff
            if result.kind == "stop":
                with self._cond:
                    self._stopped = True
                    self._events.clear()
                    self._catalogs.clear()
                    self._feedback.clear()
                self.log.warn_once(
                    "unauthenticated",
                    "collector rejected SANCHO_TOKEN (unauthenticated); telemetry stopped for this process",
                )
                return 0.0
            if result.kind == "drop":
                if result.unimplemented and path == EXPORT_FEEDBACK_PATH:
                    self.log.debug(f"collector does not support ExportFeedback; dropped {what}")
                else:
                    self.log.debug(f"dropped {what}: {result.message}")
                return 0.0
            if self._closing or attempt == self.config.max_attempts:
                break
            delay = min(_BACKOFF_MAX, _BACKOFF_BASE * (2 ** (attempt - 1)))
            delay = max(delay * (0.5 + random.random() / 2), result.backoff)
            self.log.debug(f"export failed ({result.message}); retry {attempt} in {delay:.2f}s")
            self._sleep(delay)
            if self._stopped:
                return 0.0
        self.log.debug(f"gave up on {what}")
        return 0.0

    def _post(self, path: str, body: bytes, rejected_key: str = "rejectedEvents") -> _Result:
        endpoint = self.config.endpoint or ""
        req = urllib.request.Request(
            endpoint + path,
            data=body,
            method="POST",
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {self.config.token}",
                "User-Agent": f"{SDK_NAME}/{__version__}",
                "Connect-Protocol-Version": "1",
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=self.config.request_timeout) as resp:
                raw = resp.read()
            data = _json(raw)
            backoff = _as_float(data.get("backoffMs")) / 1000.0
            rejected = data.get(rejected_key) or []
            if rejected:
                self.log.debug(f"collector rejected {len(rejected)} items: {rejected[:3]}")
            return _Result("ok", backoff=backoff)
        except urllib.error.HTTPError as err:
            try:
                raw = err.read()
            except Exception:
                raw = b""
            data = _json(raw)
            code = str(data.get("code") or "")
            message = f"HTTP {err.code} {code} {data.get('message') or ''}".strip()
            retry_after = _retry_after(err.headers.get("Retry-After") if err.headers else None)
            if code == "unauthenticated" or (not code and err.code == 401):
                return _Result("stop", message=message)
            if code in _RETRYABLE_CODES or (not code and err.code in _RETRYABLE_HTTP):
                return _Result("retry", backoff=retry_after, message=message)
            unimplemented = code == "unimplemented" or err.code == 404
            return _Result("drop", message=message, unimplemented=unimplemented)
        except Exception as err:  # network errors, timeouts, bad URLs
            return _Result("retry", message=repr(err))


def _companion_loop(ref: weakref.ref[Client], wake: threading.Event) -> None:
    """Poll the agent companion settings until the client shuts down or is collected."""
    try:
        while True:
            client = ref()
            if client is None or client._closing or client._stopped:
                return
            delay = client.refresh_companion()
            del client
            if delay is None:
                return
            wake.wait(delay)
            wake.clear()
    except Exception:  # pragma: no cover - defensive
        return


def _rating(value: Any) -> str | None:
    if not isinstance(value, str):
        return None
    return _RATINGS.get(value.strip().lower())


def _short(value: Any, limit: int) -> str:
    if value is None:
        return ""
    return truncate_utf8(str(value).strip(), limit)[0]


def _attributes(value: Any) -> dict[str, str]:
    """Free-form labels with the collector's bounds: at most 32, keys <= 64 and values <= 256 bytes."""
    if not isinstance(value, Mapping):
        return {}
    out: dict[str, str] = {}
    for k, v in value.items():
        if len(out) >= _MAX_ATTRIBUTES:
            break
        if not isinstance(k, str) or not k or v is None:
            continue
        out[truncate_utf8(k, _MAX_ATTR_KEY_BYTES)[0]] = truncate_utf8(str(v), _MAX_ATTR_VALUE_BYTES)[0]
    return out


def _json(raw: bytes) -> dict[str, Any]:
    try:
        data = json.loads(raw.decode("utf-8")) if raw else {}
        return data if isinstance(data, dict) else {}
    except Exception:
        return {}


def _as_float(value: Any) -> float:
    try:
        return max(0.0, float(value or 0))
    except (TypeError, ValueError):
        return 0.0


def _retry_after(value: str | None) -> float:
    if not value:
        return 0.0
    return min(_BACKOFF_MAX * 4, _as_float(value))


# Flush every live client once at interpreter exit (best effort, bounded).
_live: weakref.WeakSet[Client] = weakref.WeakSet()
_atexit_lock = threading.Lock()
_atexit_registered = False


def _register_atexit(client: Client) -> None:
    global _atexit_registered
    with _atexit_lock:
        _live.add(client)
        if not _atexit_registered:
            atexit.register(_shutdown_all)
            _atexit_registered = True


def _shutdown_all() -> None:
    for client in list(_live):
        with contextlib.suppress(Exception):
            client.shutdown(timeout=1.5)


# Which client recorded an event, for the module-level feedback() (bounded, weak references).
_enabled_clients: weakref.WeakSet[Client] = weakref.WeakSet()
_event_clients: OrderedDict[str, weakref.ref[Client]] = OrderedDict()
_event_clients_lock = threading.Lock()


def _remember_event_client(event_id: str, client: Client) -> None:
    with _event_clients_lock:
        _event_clients[event_id] = weakref.ref(client)
        _event_clients.move_to_end(event_id)
        while len(_event_clients) > _MAX_RECENT_EVENTS:
            _event_clients.popitem(last=False)


def _client_for_event(event_id: str) -> Client | None:
    with _event_clients_lock:
        ref = _event_clients.get(event_id)
    return ref() if ref is not None else None


def feedback(
    *,
    rating: str,
    event_id: str | None = None,
    request_id: str | int | None = None,
    session_key: str | None = None,
    target: str | None = None,
    reason: str | None = None,
    attributes: Mapping[str, str] | None = None,
) -> str | None:
    """Report outcome feedback for an MCP request; see :meth:`Client.feedback`.

    Uses the client that recorded the event, else the only live client in this process.
    Never raises; returns the feedback id, or None when the feedback was dropped."""
    try:
        client = _client_for_event(str(event_id).strip()) if event_id else None
        if client is None:
            live = [c for c in list(_enabled_clients) if c.enabled and not c._closing and not c._stopped]
            if len(live) != 1:
                return None
            client = live[0]
        return client.feedback(
            rating=rating,
            event_id=event_id,
            request_id=request_id,
            session_key=session_key,
            target=target,
            reason=reason,
            attributes=attributes,
        )
    except Exception:  # pragma: no cover - defensive
        return None
