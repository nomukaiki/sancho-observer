"""Unit tests for the agent companion (ADR 0016)."""

from __future__ import annotations

from sancho_observer import _companion as comp


def test_call_ref_round_trip() -> None:
    event_id = "3f2a9c1e-0b7d-4e6f-8a1b-2c3d4e5f6a7b"
    assert comp.call_ref(event_id) == "fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b"
    assert comp.event_id_from_ref(comp.call_ref(event_id)) == event_id
    assert comp.event_id_from_ref("fb-xyz") is None
    assert comp.event_id_from_ref(7) is None


def test_tool_hash_matches_other_sdks() -> None:
    tool = {"name": "search", "description": "Find <things> & more", "inputSchemaJson": '{"type":"object"}'}
    assert comp.tool_hash(tool) == "1d8fcc2b61482443109b5bf7eec0b608"  # same value in the TS and Go SDKs


def test_code_ceiling() -> None:
    remote = {
        "collection": {"capturePayloads": "PAYLOAD_CAPTURE_ARGUMENTS"},
        "surveys": {"feedbackTool": True},
    }
    off = comp.CompanionState(3, remote, False, False)
    assert off.payload_mode() == comp.PAYLOADS_OFF
    assert not off.feedback_tool_enabled()
    assert off.blocked == ["capture_payloads", "surveys"]
    on = comp.CompanionState(3, remote, "remote", True)
    assert on.payload_mode() == comp.PAYLOADS_ARGUMENTS
    assert on.feedback_tool_enabled()
    assert on.blocked == []
    assert comp.CompanionState(0, {}, "remote", True).payload_mode() == comp.PAYLOADS_OFF
    assert comp.CompanionState(0, {}, True, True).payload_mode() == comp.PAYLOADS_ALL


def test_answer_validation() -> None:
    state = comp.CompanionState(
        1,
        {"surveys": {"feedbackTool": True, "questions": [{"key": "found_it", "type": "ANSWER_TYPE_YES_NO"}]}},
        False,
        True,
    )
    s = comp.Surveys()
    assert (
        s.answer(state, {"tool": "search"}, "k")[1]
        == 'Give "outcome": one of useful, partly_useful, not_useful, wrong_tool.'
    )
    assert "data_fit" in (
        s.answer(state, {"tool": "x", "outcome": "useful", "data_fit": "huge"}, "k")[1] or ""
    )
    item, problem = s.answer(
        state,
        {
            "tool": "search",
            "outcome": "not_useful",
            "used_instead": ["grep", 3],
            "found_it": "no",
            "goal": " find ",
        },
        "k",
    )
    assert problem is None and item is not None
    assert item["outcome"] == "FEEDBACK_OUTCOME_NOT_USEFUL"
    assert item["source"] == "FEEDBACK_SOURCE_AGENT_TOOL"
    assert {a["key"] for a in item["answers"]} == {"goal", "used_instead", "found_it"}
    item, problem = s.answer(state, {"tool": "*", "task_complete": "yes"}, "k")
    assert item is not None and "outcome" not in item
    for _ in range(30):
        s.answer(state, {"tool": "*", "task_complete": "yes"}, "k2")
    assert s.answer(state, {"tool": "*", "task_complete": "yes"}, "k2") == (None, None)  # 20 per session
