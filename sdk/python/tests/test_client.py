from __future__ import annotations

import re
import subprocess
import sys
import textwrap
import threading
import time
from pathlib import Path

import pytest

import sancho_observer
from sancho_observer import Client

from .conftest import FakeCollector


def make_client(collector: FakeCollector, **kw: object) -> Client:
    kw.setdefault("flush_interval", 60.0)
    return Client(token="sancho_test", endpoint=collector.url, server_name="demo", **kw)  # type: ignore[arg-type]


def test_version_matches_pyproject() -> None:
    text = (Path(__file__).parent.parent / "pyproject.toml").read_text()
    match = re.search(r'^version = "([^"]+)"', text, re.MULTILINE)
    assert match is not None
    assert match.group(1) == sancho_observer.__version__


def test_export_json_body(collector: FakeCollector) -> None:
    client = make_client(collector, server_version="1.4.0", attributes={"env": "test"})
    client.record(
        {"method": "tools/call", "target": "search", "status": "CALL_STATUS_OK", "durationUs": 1530}
    )
    assert client.flush(5)

    assert len(collector.requests) == 1
    req = collector.requests[0]
    assert req.path == "/sancho.collector.v1.CollectorService/Export"
    assert req.headers["authorization"] == "Bearer sancho_test"
    assert req.headers["content-type"] == "application/json"
    resource = req.body["resource"]
    assert resource["sdkName"] == "sancho-python"
    assert resource["sdkLanguage"] == "python"
    assert resource["sdkVersion"] == sancho_observer.__version__
    assert resource["serverName"] == "demo"
    assert resource["serverVersion"] == "1.4.0"
    assert resource["attributes"] == {"env": "test"}
    assert re.fullmatch(r"[0-9a-f]{32}", resource["instanceId"])
    (event,) = req.body["events"]
    # 64-bit integers travel as strings in Connect JSON.
    assert event["durationUs"] == "1530"
    assert isinstance(event["startTimeUnixNano"], str)
    assert abs(int(event["startTimeUnixNano"]) - time.time_ns()) < 60 * 10**9
    assert re.fullmatch(r"[0-9a-f-]{36}", event["eventId"])
    client.shutdown()


def test_flushes_when_batch_size_reached(collector: FakeCollector) -> None:
    client = make_client(collector, batch_size=100)
    for i in range(100):
        client.record({"method": "tools/call", "jsonrpcRequestId": str(i)})
    # Sent long before the 60 s flush interval.
    assert collector.wait_for(lambda c: len(c.events()) == 100, timeout=3)
    for i in range(100, 150):
        client.record({"method": "tools/call", "jsonrpcRequestId": str(i)})
    time.sleep(0.3)
    assert len(collector.events()) == 100  # below the threshold: waits for the interval
    assert client.flush(5)
    ids = [e["jsonrpcRequestId"] for e in collector.events()]
    assert ids == [str(i) for i in range(150)]  # order preserved
    client.shutdown()


def test_flushes_on_interval(collector: FakeCollector) -> None:
    client = make_client(collector, flush_interval=0.1)
    client.record({"method": "ping"})
    assert collector.wait_for(lambda c: len(c.events()) == 1, timeout=3)
    client.shutdown()


def test_max_batch_size_caps_requests(collector: FakeCollector) -> None:
    client = make_client(collector, batch_size=10_000, max_queue_size=10_000)
    for _ in range(2500):
        client.record({"method": "ping"})
    assert client.flush(10)
    assert [len(r.body["events"]) for r in collector.requests] == [1000, 1000, 500]
    client.shutdown()


def test_bounded_queue_drops_oldest(collector: FakeCollector) -> None:
    client = make_client(collector, batch_size=10_000, max_queue_size=5)
    collector.respond(200, {})  # first export happens only on flush
    for i in range(8):
        client.record({"method": "ping", "jsonrpcRequestId": str(i)})
    assert client.dropped_events == 3
    assert client.flush(5)
    assert [e["jsonrpcRequestId"] for e in collector.events()] == ["3", "4", "5", "6", "7"]
    client.shutdown()


@pytest.mark.parametrize(
    "failure",
    [
        (503, {"code": "unavailable", "message": "try later"}, {}),
        (429, {"code": "resource_exhausted", "message": "slow down"}, {}),
        (502, {}, {}),  # proxy error without a Connect body
    ],
)
def test_retries_same_event_ids(
    collector: FakeCollector, failure: tuple[int, dict[str, str], dict[str, str]]
) -> None:
    collector.respond(*failure)
    collector.respond(*failure)
    client = make_client(collector)
    for _ in range(3):
        client.record({"method": "tools/call"})
    assert client.flush(5)
    assert len(collector.requests) == 3
    batches = [[e["eventId"] for e in r.body["events"]] for r in collector.requests]
    assert batches[0] == batches[1] == batches[2]
    assert len(set(batches[0])) == 3
    client.shutdown()


def test_retry_honours_retry_after(collector: FakeCollector) -> None:
    collector.respond(429, {"code": "resource_exhausted"}, {"Retry-After": "0.3"})
    client = make_client(collector)
    client.record({"method": "ping"})
    assert client.flush(5)
    assert len(collector.requests) == 2
    assert collector.requests[1].at - collector.requests[0].at >= 0.25
    client.shutdown()


def test_honours_backoff_ms(collector: FakeCollector) -> None:
    collector.respond(200, {"acceptedEvents": 1, "backoffMs": 400})
    client = make_client(collector, batch_size=1)
    client.record({"method": "ping"})
    assert collector.wait_for(lambda c: len(c.requests) == 1)
    client.record({"method": "ping"})
    assert collector.wait_for(lambda c: len(c.requests) == 2)
    assert collector.requests[1].at - collector.requests[0].at >= 0.35
    client.shutdown()


def test_gives_up_after_max_attempts(collector: FakeCollector) -> None:
    for _ in range(3):
        collector.respond(503, {"code": "unavailable"})
    client = make_client(collector, max_attempts=3)
    client.record({"method": "ping"})
    assert client.flush(5)
    assert len(collector.requests) == 3
    client.record({"method": "ping"})
    assert client.flush(5)
    assert len(collector.requests) == 4  # next batch goes out normally
    client.shutdown()


def test_invalid_argument_drops_batch(collector: FakeCollector) -> None:
    collector.respond(400, {"code": "invalid_argument", "message": "bad batch"})
    client = make_client(collector)
    client.record({"method": "ping"})
    assert client.flush(5)
    assert len(collector.requests) == 1
    client.record({"method": "ping"})
    assert client.flush(5)
    assert len(collector.requests) == 2
    client.shutdown()


def test_unauthenticated_stops_and_logs_once(
    collector: FakeCollector, capsys: pytest.CaptureFixture[str]
) -> None:
    collector.respond(401, {"code": "unauthenticated", "message": "unknown token"})
    client = make_client(collector)
    client.record({"method": "ping"})
    assert client.flush(5)
    for _ in range(5):
        client.record({"method": "ping"})
    assert client.flush(1)
    time.sleep(0.1)
    assert len(collector.requests) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert captured.err.count("unauthenticated") == 1
    client.shutdown()


def test_network_error_never_raises(capsys: pytest.CaptureFixture[str]) -> None:
    client = Client(token="t", endpoint="http://127.0.0.1:9", max_attempts=2, request_timeout=0.5, debug=True)
    client.record({"method": "ping"})
    client.flush(3)
    client.shutdown(1)
    assert capsys.readouterr().out == ""


def test_no_token_is_a_complete_noop(collector: FakeCollector, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("SANCHO_ENDPOINT", collector.url)
    before = threading.active_count()
    client = Client()
    assert not client.enabled
    for _ in range(10):
        client.record({"method": "ping"})
    client.record_catalog({"hash": "x"})
    assert client.flush(1)
    client.shutdown()
    assert threading.active_count() == before
    assert collector.requests == []


def test_token_without_endpoint_is_noop(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setenv("SANCHO_TOKEN", "t")
    client = Client()
    assert not client.enabled
    client.record({"method": "ping"})
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "SANCHO_ENDPOINT" in captured.err


def test_env_configuration(collector: FakeCollector, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("SANCHO_TOKEN", "from-env")
    monkeypatch.setenv("SANCHO_ENDPOINT", collector.url + "/")
    monkeypatch.setenv("SANCHO_SERVER_NAME", "env-name")
    monkeypatch.setenv("SANCHO_CAPTURE_PAYLOADS", "true")
    client = Client(server_name="explicit")
    assert client.enabled
    assert client.config.endpoint == collector.url
    assert client.config.capture_payloads
    assert client.resource()["serverName"] == "explicit"  # explicit option wins
    client.set_server_info("from-server", "9.9.9")
    assert client.resource()["serverName"] == "explicit"
    assert client.resource()["serverVersion"] == "9.9.9"
    client.record({"method": "ping"})
    assert client.flush(5)
    assert collector.requests[0].headers["authorization"] == "Bearer from-env"
    client.shutdown()


def test_debug_logs_go_to_stderr_only(collector: FakeCollector, capsys: pytest.CaptureFixture[str]) -> None:
    client = make_client(collector, debug=True)
    client.record({"method": "ping"})
    assert client.flush(5)
    client.shutdown()
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "[sancho]" in captured.err


def _run_script(code: str, env: dict[str, str], timeout: float = 20) -> subprocess.CompletedProcess[str]:
    src = str(Path(__file__).parent.parent / "src")
    return subprocess.run(
        [sys.executable, "-c", textwrap.dedent(code)],
        env={"PYTHONPATH": src, "PATH": "/usr/bin:/bin", **env},
        capture_output=True,
        text=True,
        timeout=timeout,
    )


def test_flushes_at_exit_without_shutdown(collector: FakeCollector) -> None:
    proc = _run_script(
        """
        from sancho_observer import Client
        c = Client(flush_interval=60)
        for _ in range(3):
            c.record({"method": "ping"})
        """,
        {"SANCHO_TOKEN": "t", "SANCHO_ENDPOINT": collector.url},
    )
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout == ""
    assert len(collector.events()) == 3


def test_does_not_keep_process_alive_when_collector_is_down() -> None:
    start = time.monotonic()
    proc = _run_script(
        """
        from sancho_observer import Client
        c = Client(flush_interval=0.05)
        c.record({"method": "ping"})
        """,
        {"SANCHO_TOKEN": "t", "SANCHO_ENDPOINT": "http://10.255.255.1:81"},
    )
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout == ""
    assert time.monotonic() - start < 10
