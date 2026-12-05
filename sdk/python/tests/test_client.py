from __future__ import annotations

import re
import subprocess
import sys
import textwrap
import threading
import time
from pathlib import Path
from typing import Any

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
    assert resource["attributes"] == {"env": "test", "sancho.companion.revision": "0"}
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


# ------------------------------------------------------------------ feedback


def test_feedback_by_event_id_fills_target_and_session(collector: FakeCollector) -> None:
    client = make_client(collector)
    client.record(
        {
            "eventId": "e-1",
            "method": "tools/call",
            "target": "search",
            "sessionKey": "s1",
            "jsonrpcRequestId": "7",
        }
    )
    fid = client.feedback(
        rating="positive", event_id="e-1", reason="  spot on  ", attributes={"source": "thumbs"}
    )
    assert fid is not None and re.fullmatch(r"[0-9a-f-]{36}", fid)
    assert client.flush(5)
    paths = [r.path for r in collector.requests]
    assert paths == [
        "/sancho.collector.v1.CollectorService/Export",
        "/sancho.collector.v1.CollectorService/ExportFeedback",
    ]
    req = collector.requests[1]
    assert req.headers["authorization"] == "Bearer sancho_test"
    assert req.headers["content-type"] == "application/json"
    assert req.body["resource"] == collector.requests[0].body["resource"]
    (item,) = req.body["feedback"]
    assert isinstance(item.pop("timeUnixNano"), str)
    assert item == {
        "feedbackId": fid,
        "eventId": "e-1",
        "sessionKey": "s1",
        "target": "search",
        "rating": "FEEDBACK_RATING_POSITIVE",
        "reason": "spot on",
        "attributes": {"source": "thumbs"},
    }
    client.shutdown()


def test_feedback_explicit_values_win(collector: FakeCollector) -> None:
    client = make_client(collector)
    client.record({"eventId": "e-1", "method": "tools/call", "target": "search", "sessionKey": "s1"})
    client.feedback(rating="FEEDBACK_RATING_NEGATIVE", event_id="e-1", target="other")
    client.feedback(rating="negative", event_id="unknown-event")
    assert client.flush(5)
    first, second = collector.feedback()
    assert first["target"] == "other" and first["sessionKey"] == "s1"
    assert first["rating"] == "FEEDBACK_RATING_NEGATIVE"
    # An unknown event id is still sent as given.
    assert second["eventId"] == "unknown-event" and "target" not in second
    client.shutdown()


def test_feedback_by_request_id(collector: FakeCollector) -> None:
    client = make_client(collector)
    client.record(
        {"eventId": "e-1", "method": "tools/call", "target": "a", "sessionKey": "s1", "jsonrpcRequestId": "1"}
    )
    client.record(
        {"eventId": "e-2", "method": "tools/call", "target": "b", "sessionKey": "s2", "jsonrpcRequestId": "1"}
    )
    client.record(
        {"eventId": "e-3", "method": "tools/call", "target": "c", "sessionKey": "s2", "jsonrpcRequestId": "2"}
    )
    client.feedback(rating="positive", request_id=2)  # unique
    client.feedback(rating="positive", request_id=1)  # ambiguous: unlinked
    client.feedback(rating="positive", request_id=1, session_key="s2")  # exact match
    client.feedback(rating="positive", request_id=99, session_key="s9")  # unknown: unlinked
    assert client.flush(5)
    unique, ambiguous, exact, unknown = collector.feedback()
    assert (unique["eventId"], unique["target"], unique["sessionKey"], unique["jsonrpcRequestId"]) == (
        "e-3",
        "c",
        "s2",
        "2",
    )
    assert "eventId" not in ambiguous and "target" not in ambiguous and "sessionKey" not in ambiguous
    assert ambiguous["jsonrpcRequestId"] == "1"
    assert (exact["eventId"], exact["target"]) == ("e-2", "b")
    assert "eventId" not in unknown
    assert (unknown["jsonrpcRequestId"], unknown["sessionKey"]) == ("99", "s9")
    client.shutdown()


def test_feedback_registry_is_bounded(collector: FakeCollector, monkeypatch: pytest.MonkeyPatch) -> None:
    from sancho_observer import _client

    monkeypatch.setattr(_client, "_MAX_RECENT_EVENTS", 3)
    client = make_client(collector, max_queue_size=10)
    for i in range(5):
        client.record({"eventId": f"e-{i}", "method": "tools/call", "jsonrpcRequestId": str(i)})
    assert list(client._recent) == ["e-2", "e-3", "e-4"]
    assert set(client._recent_by_request) == {"2", "3", "4"}
    client.shutdown()


def test_feedback_invalid_input(collector: FakeCollector) -> None:
    client = make_client(collector)
    for rating in ("meh", "", None, 1, True, "FEEDBACK_RATING_UNSPECIFIED"):
        assert client.feedback(rating=rating) is None  # type: ignore[arg-type]
    fid = client.feedback(
        rating=" Positive ",
        reason="é" * 2000,
        attributes={f"k{i}": i for i in range(50)} | {"": "empty"},  # type: ignore[operator]
    )
    assert fid is not None
    assert client.flush(5)
    (item,) = collector.feedback()
    assert item["rating"] == "FEEDBACK_RATING_POSITIVE"
    assert len(item["reason"].encode()) <= 1024
    assert len(item["attributes"]) == 32 and "" not in item["attributes"]
    assert item["attributes"]["k0"] == "0"
    assert "eventId" not in item
    client.shutdown()


@pytest.mark.parametrize(
    "failure",
    [(404, {}), (404, {"code": "unimplemented", "message": "no such rpc"}), (501, {"code": "unimplemented"})],
)
def test_feedback_unimplemented_drops_without_affecting_events(
    collector: FakeCollector, failure: tuple[int, dict[str, str]]
) -> None:
    client = make_client(collector, debug=True)
    collector.respond(200, {"acceptedEvents": 1})
    collector.respond(*failure)
    client.record({"method": "tools/call"})
    client.feedback(rating="positive")
    assert client.flush(5)
    assert len(collector.requests) == 2  # no retry of the feedback batch
    client.record({"method": "tools/call"})
    assert client.flush(5)
    assert len(collector.events()) == 2  # events keep flowing
    assert len(collector.requests) == 3
    assert collector.requests[-1].path.endswith("/Export")
    client.shutdown()


def test_feedback_retries_with_same_ids(collector: FakeCollector) -> None:
    collector.respond(503, {"code": "unavailable"})
    client = make_client(collector)
    fid = client.feedback(rating="negative")
    assert client.flush(5)
    assert [r.path.rsplit("/", 1)[1] for r in collector.requests] == ["ExportFeedback", "ExportFeedback"]
    assert [f["feedbackId"] for f in collector.feedback()] == [fid, fid]
    client.shutdown()


def test_feedback_delivered_on_shutdown(collector: FakeCollector) -> None:
    client = make_client(collector)
    client.feedback(rating="positive")
    client.shutdown()
    assert len(collector.feedback()) == 1
    assert client.feedback(rating="positive") is None  # after shutdown


def test_feedback_disabled_client_returns_none(collector: FakeCollector) -> None:
    client = Client(endpoint=collector.url)
    assert not client.enabled
    assert client.feedback(rating="positive") is None
    assert sancho_observer.feedback(rating="positive", event_id="nope") is None


def test_module_feedback_routes_to_recording_client(
    collector: FakeCollector, monkeypatch: pytest.MonkeyPatch
) -> None:
    import weakref

    from sancho_observer import _client

    monkeypatch.setattr(_client, "_enabled_clients", weakref.WeakSet())
    assert sancho_observer.feedback(rating="positive") is None  # no client at all
    a = make_client(collector)
    b = make_client(collector)
    b.record({"eventId": "e-b", "method": "tools/call", "target": "t"})
    assert sancho_observer.feedback(rating="positive", event_id="e-b") is not None
    assert len(b._feedback) == 1 and not a._feedback
    assert sancho_observer.feedback(rating="positive") is None  # two live clients: ambiguous
    a.shutdown()
    assert sancho_observer.feedback(rating="negative") is not None  # the only live client
    assert len(b._feedback) == 2
    b.shutdown()
    assert len(collector.feedback()) == 2


def test_recorder_capabilities_sources(collector: FakeCollector) -> None:
    """_meta wins over the session's initialize capabilities; neither means unknown."""
    from sancho_observer._instrument import _Recorder

    client = make_client(collector)
    rec = _Recorder(client, None, "stdio")
    common: dict[str, Any] = {
        "protocol_version": "",
        "fallback_client": None,
        "session_key": "s",
        "transport": "TRANSPORT_STDIO",
    }
    meta = {"io.modelcontextprotocol/clientCapabilities": {"elicitation": {"form": {}}}}
    calls = [
        rec.begin(
            method="tools/list",
            params=None,
            request_id=1,
            meta=meta,
            fallback_capabilities={"roots": {}},
            **common,
        ),
        rec.begin(
            method="tools/list",
            params=None,
            request_id=2,
            meta=None,
            fallback_capabilities={"roots": {}},
            **common,
        ),
        rec.begin(
            method="tools/list", params=None, request_id=3, meta=None, fallback_capabilities={}, **common
        ),
        rec.begin(method="tools/list", params=None, request_id=4, meta=None, **common),
        rec.begin(
            method="initialize", params={"capabilities": {"sampling": {}}}, request_id=5, meta=None, **common
        ),
    ]
    for call in calls:
        rec.finish_result(call, {"tools": []})
    assert client.flush(5)
    events = {e["jsonrpcRequestId"]: e for e in collector.events()}
    assert events["1"]["clientCapabilities"] == ["elicitation", "elicitation.form"]
    assert events["2"]["clientCapabilities"] == ["roots"]
    assert events["3"]["clientCapabilitiesKnown"] is True and "clientCapabilities" not in events["3"]
    assert "clientCapabilities" not in events["4"] and "clientCapabilitiesKnown" not in events["4"]
    assert events["5"]["clientCapabilities"] == ["sampling"]
    assert all(e["clientCapabilitiesKnown"] for k, e in events.items() if k != "4")
    # The event id is assigned when the request begins.
    assert [events[str(i + 1)]["eventId"] for i in range(5)] == [c.event_id for c in calls]
    client.shutdown()
