from __future__ import annotations

import json
import socketserver
import threading
import time
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

import pytest

from sancho_observer import _client

SANCHO_ENV = (
    "SANCHO_TOKEN",
    "SANCHO_ENDPOINT",
    "SANCHO_SERVER_NAME",
    "SANCHO_SERVER_VERSION",
    "SANCHO_CAPTURE_PAYLOADS",
    "SANCHO_DEBUG",
    "SANCHO_IDENTITY_SALT",
    "SANCHO_REMOTE_CONFIG",
    "SANCHO_SURVEYS",
)


@dataclass
class Received:
    path: str
    headers: dict[str, str]
    body: dict[str, Any]
    at: float


@dataclass
class FakeCollector:
    """A tiny Connect-JSON collector. Queue canned responses with ``respond``."""

    url: str = ""
    requests: list[Received] = field(default_factory=list)
    responses: list[tuple[int, dict[str, Any], dict[str, str]]] = field(default_factory=list)
    lock: threading.Lock = field(default_factory=threading.Lock)
    #: Agent companion settings requests, kept apart from exports. Without ``config`` the
    #: collector answers 404 (no settings), which stops the SDK from polling.
    config_requests: list[Received] = field(default_factory=list)
    config: dict[str, Any] | None = None

    def respond(
        self, status: int, body: dict[str, Any] | None = None, headers: dict[str, str] | None = None
    ) -> None:
        with self.lock:
            self.responses.append((status, body or {}, headers or {}))

    def events(self) -> list[dict[str, Any]]:
        return [e for r in self.requests for e in r.body.get("events", [])]

    def catalogs(self) -> list[dict[str, Any]]:
        return [c for r in self.requests for c in r.body.get("catalogs", [])]

    def feedback(self) -> list[dict[str, Any]]:
        return [f for r in self.requests for f in r.body.get("feedback", [])]

    def wait_for(self, predicate: Callable[[FakeCollector], bool], timeout: float = 5.0) -> bool:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if predicate(self):
                return True
            time.sleep(0.01)
        return predicate(self)


@pytest.fixture(autouse=True)
def clean_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for name in SANCHO_ENV:
        monkeypatch.delenv(name, raising=False)
    # Fast retries in tests.
    monkeypatch.setattr(_client, "_BACKOFF_BASE", 0.01)


@pytest.fixture
def collector() -> Iterator[FakeCollector]:
    state = FakeCollector()

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self) -> None:
            length = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(length) or b"{}")
            if self.path == _client.COMPANION_PATH:
                with state.lock:
                    state.config_requests.append(
                        Received(
                            self.path, {k.lower(): v for k, v in self.headers.items()}, body, time.monotonic()
                        )
                    )
                    config = state.config
                raw = json.dumps(config if config is not None else {"code": "unimplemented"}).encode()
                self.send_response(200 if config is not None else 404)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)
                return
            with state.lock:
                state.requests.append(
                    Received(
                        self.path, {k.lower(): v for k, v in self.headers.items()}, body, time.monotonic()
                    )
                )
                status, payload, headers = (
                    state.responses.pop(0)
                    if state.responses
                    else (
                        200,
                        {
                            "acceptedEvents": len(body.get("events", [])),
                            "acceptedFeedback": len(body.get("feedback", [])),
                        },
                        {},
                    )
                )
            raw = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            for k, v in headers.items():
                self.send_header(k, v)
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, format: str, *args: Any) -> None:
            pass

    class Server(ThreadingHTTPServer):
        daemon_threads = True

        def server_bind(self) -> None:  # skip the reverse DNS lookup in HTTPServer.server_bind
            socketserver.TCPServer.server_bind(self)
            self.server_name, self.server_port = "127.0.0.1", self.server_address[1]

    server = Server(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    state.url = f"http://127.0.0.1:{server.server_address[1]}"
    try:
        yield state
    finally:
        server.shutdown()
        server.server_close()
