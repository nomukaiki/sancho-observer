"""Batching exporter: a bounded queue drained by one daemon thread over plain HTTP.

The request path only appends to a deque. All network I/O happens on a daemon thread, so
recording never blocks a request and never keeps the process alive at exit.
"""

from __future__ import annotations

import atexit
import contextlib
import json
import random
import threading
import time
import urllib.error
import urllib.request
import uuid
import weakref
from collections import deque
from collections.abc import Mapping
from typing import Any

from ._config import Logger, Options, Resolved, resolve
from ._version import __version__

EXPORT_PATH = "/sancho.collector.v1.CollectorService/Export"
SDK_NAME = "sancho-python"
SDK_LANGUAGE = "python"

_RETRYABLE_CODES = {"unavailable", "resource_exhausted"}
_RETRYABLE_HTTP = {429, 502, 503, 504}
_MAX_CATALOGS_PER_BATCH = 5
_BACKOFF_BASE = 0.5
_BACKOFF_MAX = 30.0


class _Result:
    __slots__ = ("backoff", "kind", "message")

    def __init__(self, kind: str, backoff: float = 0.0, message: str = "") -> None:
        # kind: ok | retry | drop | stop
        self.kind = kind
        self.backoff = backoff
        self.message = message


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
        self._cond = threading.Condition()
        self._thread: threading.Thread | None = None
        self._stopped = False  # unauthenticated or shut down: drop everything
        self._closing = False
        self._flush_waiters = 0
        self._inflight = False
        self._dropped = 0
        self.enabled = self.config.enabled
        if self.config.token and not self.config.endpoint:
            self.log.warn_once(
                "no-endpoint", "SANCHO_TOKEN is set but SANCHO_ENDPOINT is not; telemetry is disabled"
            )
        if self.enabled:
            self.log.debug(f"enabled, endpoint={self.config.endpoint}")

    # ----------------------------------------------------------------- identity

    def set_server_info(self, name: str | None, version: str | None) -> None:
        """Server identity reported with every batch. Explicit options and env vars win."""
        if not self.config.server_name and name:
            self._server_name = str(name)
        if not self.config.server_version and version:
            self._server_version = str(version)

    def resource(self) -> dict[str, Any]:
        res: dict[str, Any] = {
            "sdkName": SDK_NAME,
            "sdkVersion": __version__,
            "sdkLanguage": SDK_LANGUAGE,
            "serverName": self._server_name,
            "serverVersion": self._server_version,
            "instanceId": self.instance_id,
        }
        if self.config.attributes:
            res["attributes"] = {str(k): str(v) for k, v in self.config.attributes.items()}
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
            with self._cond:
                self._catalogs.append(dict(snapshot))
                self._ensure_thread()
                self._cond.notify_all()
        except Exception as exc:  # pragma: no cover - defensive
            self.log.debug(f"record_catalog failed: {exc!r}")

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
        return bool(self._events or self._catalogs or self._inflight)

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
                        or (self._flush_waiters and self._events)
                        or len(self._events) >= cfg.batch_size
                        or (self._events and time.monotonic() >= next_flush)
                    ):
                        wait = next_flush - time.monotonic() if self._events else cfg.flush_interval
                        self._cond.wait(max(0.01, wait))
                    if self._stopped:
                        self._events.clear()
                        self._catalogs.clear()
                        self._cond.notify_all()
                        return
                    batch = self._take_batch()
                    if batch is None:
                        self._cond.notify_all()
                        if self._closing:
                            return
                        next_flush = time.monotonic() + cfg.flush_interval
                        continue
                    self._inflight = True
                try:
                    pause = self._deliver(batch)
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
        body = json.dumps(batch, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
        n = len(batch.get("events", ()))
        for attempt in range(1, self.config.max_attempts + 1):
            result = self._post(body)
            if result.kind == "ok":
                self.log.debug(f"exported {n} events, {len(batch.get('catalogs', ()))} catalogs")
                return result.backoff
            if result.kind == "stop":
                with self._cond:
                    self._stopped = True
                    self._events.clear()
                    self._catalogs.clear()
                self.log.warn_once(
                    "unauthenticated",
                    "collector rejected SANCHO_TOKEN (unauthenticated); telemetry stopped for this process",
                )
                return 0.0
            if result.kind == "drop":
                self.log.debug(f"dropped batch of {n} events: {result.message}")
                return 0.0
            if self._closing or attempt == self.config.max_attempts:
                break
            delay = min(_BACKOFF_MAX, _BACKOFF_BASE * (2 ** (attempt - 1)))
            delay = max(delay * (0.5 + random.random() / 2), result.backoff)
            self.log.debug(f"export failed ({result.message}); retry {attempt} in {delay:.2f}s")
            self._sleep(delay)
            if self._stopped:
                return 0.0
        self.log.debug(f"gave up on batch of {n} events")
        return 0.0

    def _post(self, body: bytes) -> _Result:
        endpoint = self.config.endpoint or ""
        req = urllib.request.Request(
            endpoint + EXPORT_PATH,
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
            rejected = data.get("rejectedEvents") or []
            if rejected:
                self.log.debug(f"collector rejected {len(rejected)} events: {rejected[:3]}")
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
            return _Result("drop", message=message)
        except Exception as err:  # network errors, timeouts, bad URLs
            return _Result("retry", message=repr(err))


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
