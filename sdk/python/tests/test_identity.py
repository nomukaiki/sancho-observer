"""User and account context (ADR 0012): hashing, limits, resolver and setter semantics."""

from __future__ import annotations

import asyncio
import contextvars
from typing import Any

import pytest

import sancho_observer
from sancho_observer import IdentifyContext, Identity, hash_identity, set_identity
from sancho_observer._instrument import _Recorder

UNSALTED_USER = "fcdec6df4d44dbc637c7c5b58efface5"
PEPPER_USER = "b2960a128fd2b0ea78f70f2f435c5279"
PEPPER_ACCT = "6106b707a4a05b17b8baff47bc6af9b3"


def test_hash_vectors() -> None:
    assert hash_identity("user-123") == UNSALTED_USER
    assert hash_identity("user-123", "pepper") == PEPPER_USER
    assert hash_identity("acct-9", "pepper") == PEPPER_ACCT
    assert hash_identity("  user-123\n") == UNSALTED_USER  # trimmed first
    assert hash_identity("user-123", "") == UNSALTED_USER  # empty salt = no salt


def recorder(**options: Any) -> tuple[_Recorder, list[dict[str, Any]]]:
    client = sancho_observer.Client(token="t", endpoint="http://127.0.0.1:9", **options)
    events: list[dict[str, Any]] = []
    client.record = events.append  # type: ignore[method-assign]
    return _Recorder(client, None, None), events


def run_request(
    rec: _Recorder,
    handler: Any = None,
    *,
    method: str = "tools/call",
    params: Any = None,
    headers: Any = None,
    session_id: str = "",
) -> None:
    call = rec.begin(
        method=method,
        params=params if params is not None else {"name": "search", "arguments": {"q": "x"}},
        request_id=1,
        meta=None,
        protocol_version="2025-11-25",
        fallback_client=None,
        session_key=session_id,
        transport="TRANSPORT_STDIO",
        headers=headers,
        session_id=session_id,
    )
    with rec.handling(call):
        if handler is not None:
            handler()
    rec.finish_result(call, {"content": []})


def test_hashed_by_default_and_salt_from_env(monkeypatch: pytest.MonkeyPatch) -> None:
    rec, events = recorder(identify=lambda ctx: Identity(user_id="user-123", account_id="acct-9"))
    run_request(rec)
    assert events[0]["userId"] == UNSALTED_USER
    assert "accountId" in events[0] and len(events[0]["accountId"]) == 32

    monkeypatch.setenv("SANCHO_IDENTITY_SALT", "pepper")
    rec, events = recorder(identify=lambda ctx: Identity(user_id=" user-123 ", account_id="acct-9"))
    run_request(rec)
    assert events[0]["userId"] == PEPPER_USER
    assert events[0]["accountId"] == PEPPER_ACCT

    # The option wins over the environment.
    rec, events = recorder(identity_salt="other", identify=lambda ctx: Identity(user_id="user-123"))
    run_request(rec)
    assert events[0]["userId"] == hash_identity("user-123", "other") != PEPPER_USER


def test_opt_out_sends_raw_ids_trimmed_and_truncated() -> None:
    long_id = "é" * 100  # 200 bytes
    rec, events = recorder(
        hash_identities=False, identify=lambda ctx: Identity(user_id="  user-123 ", account_id=long_id)
    )
    run_request(rec)
    assert events[0]["userId"] == "user-123"
    assert events[0]["accountId"] == "é" * 64
    assert len(events[0]["accountId"].encode()) == 128


def test_empty_values_are_omitted() -> None:
    rec, events = recorder(identify=lambda ctx: Identity(user_id="   ", account_id="", traits={}))
    run_request(rec)
    rec2, events2 = recorder(identify=lambda ctx: None)
    run_request(rec2)
    for e in events + events2:
        assert "userId" not in e and "accountId" not in e and "traits" not in e


def test_trait_limits() -> None:
    traits: dict[Any, Any] = {
        "": "dropped",
        "plan": "pro",
        "seats": 12,
        "ratio": 1.5,
        "whole": 2.0,
        "trial": True,
        "nested": {"a": 1},
        "none": None,
        "  ": "blank key",
        "empty": "",
        "nan": float("nan"),
        "k" * 70: "v" * 200,
        5: "non-string key",
    }
    traits.update({f"extra{i}": "x" for i in range(10)})
    rec, events = recorder(identify=lambda ctx: Identity(user_id="u", traits=traits))
    run_request(rec)
    out = events[0]["traits"]
    assert len(out) == 8
    assert out["plan"] == "pro"
    assert out["seats"] == "12"
    assert out["ratio"] == "1.5"
    assert out["whole"] == "2"
    assert out["trial"] == "true"
    assert out["k" * 64] == "v" * 128
    assert not {"nested", "none", "", "  ", "empty", "nan"} & set(out)
    assert list(out)[-2:] == ["extra0", "extra1"]  # extra entries dropped in order
    assert len(events[0]["userId"]) == 32  # traits are never hashed, ids are


def test_resolver_context() -> None:
    seen: list[IdentifyContext] = []

    def identify(ctx: IdentifyContext) -> Identity:
        seen.append(ctx)
        return Identity(user_id=ctx.headers["x-user"] if ctx.headers else None)

    rec, events = recorder(identify=identify, hash_identities=False)
    run_request(rec, headers={"x-user": "alice"}, session_id="sess-1")
    (ctx,) = seen
    assert ctx.method == "tools/call"
    assert ctx.target == "search"
    assert ctx.params == {"name": "search", "arguments": {"q": "x"}}
    assert ctx.session_id == "sess-1"
    assert ctx.auth_info is None
    assert events[0]["userId"] == "alice"


def test_resolver_may_return_a_mapping() -> None:
    rec, events = recorder(
        hash_identities=False, identify=lambda ctx: {"user_id": "u1", "accountId": "a1", "traits": {"p": 1}}
    )
    run_request(rec)
    assert (events[0]["userId"], events[0]["accountId"], events[0]["traits"]) == ("u1", "a1", {"p": "1"})


def test_setter_overrides_resolver_field_by_field() -> None:
    rec, events = recorder(
        hash_identities=False,
        identify=lambda ctx: Identity(
            user_id="from-resolver", account_id="acct", traits={"plan": "free", "a": 1}
        ),
    )

    def handler() -> None:
        set_identity(user_id="from-handler", traits={"plan": "pro"})
        set_identity(traits={"b": "2"})

    run_request(rec, handler)
    e = events[0]
    assert e["userId"] == "from-handler"
    assert e["accountId"] == "acct"
    assert e["traits"] == {"plan": "pro", "a": "1", "b": "2"}


def test_setter_without_resolver_and_in_threads_and_tasks() -> None:
    rec, events = recorder()

    def handler() -> None:
        # Sync tools run in a worker thread with a copy of the context (anyio.to_thread).
        contextvars.copy_context().run(lambda: set_identity(user_id="user-123"))

        async def task() -> None:
            set_identity(account_id="acct-9")

        asyncio.run(task())

    run_request(rec, handler)
    assert events[0]["userId"] == UNSALTED_USER
    assert events[0]["accountId"] == hash_identity("acct-9")


def test_setter_is_noop_outside_a_request_and_after_the_event() -> None:
    set_identity(user_id="nobody", traits={"x": 1})  # no request: nothing happens, no error
    set_identity(traits="not a mapping")  # type: ignore[arg-type]
    rec, events = recorder()
    ctx = contextvars.copy_context()

    def handler() -> None:
        nonlocal ctx
        ctx = contextvars.copy_context()

    run_request(rec, handler)
    ctx.run(lambda: set_identity(user_id="late"))  # after the event was built
    assert "userId" not in events[0]


def test_throwing_resolver_sends_event_without_identity(capsys: pytest.CaptureFixture[str]) -> None:
    def identify(ctx: IdentifyContext) -> Identity:
        raise RuntimeError("resolver bug")

    rec, events = recorder(identify=identify)
    run_request(rec, lambda: set_identity(traits={"plan": "pro"}))
    assert len(events) == 1
    assert "userId" not in events[0]
    assert events[0]["traits"] == {"plan": "pro"}  # the setter still applies
    captured = capsys.readouterr()
    assert captured.out == "" and captured.err == ""  # logged only in debug mode

    rec, events = recorder(identify=identify, debug=True)
    run_request(rec)
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "identify failed" in captured.err and "resolver bug" in captured.err


def test_no_token_never_calls_resolver() -> None:
    calls: list[Any] = []
    client = sancho_observer.Client(identify=calls.append)
    assert not client.enabled
    set_identity(user_id="x")
    assert calls == []


def test_async_resolver_is_ignored_without_warnings(recwarn: pytest.WarningsRecorder) -> None:
    async def identify(ctx: IdentifyContext) -> Identity:
        return Identity(user_id="u")

    rec, events = recorder(identify=identify)
    run_request(rec)
    assert "userId" not in events[0]
    assert not [w for w in recwarn if "never awaited" in str(w.message)]


def test_setter_traits_survive_the_limit() -> None:
    rec, events = recorder(identify=lambda ctx: Identity(traits={f"r{i}": i for i in range(8)}))
    run_request(rec, lambda: set_identity(traits={"plan": "pro", "r0": "over"}))
    out = events[0]["traits"]
    assert len(out) == 8
    assert out["plan"] == "pro" and out["r0"] == "over"
    assert "r7" not in out
