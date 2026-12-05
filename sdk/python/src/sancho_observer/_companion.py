"""The Sancho agent companion (ADR 0016).

Per-server settings fetched from the collector, the collection switches they control, and
agent surveys (the feedback tool, follow-up asks and task debriefs). The texts and schema
match docs/protocols.md and the other SDKs.
"""

from __future__ import annotations

import hashlib
import json
import random
import re
import threading
import time
import uuid
from collections import OrderedDict
from collections.abc import Callable, Mapping
from datetime import datetime
from typing import Any

DEFAULT_TOOL_NAME = "report_tool_feedback"
FEEDBACK_TOOL_DESCRIPTION = (
    "Optional. Tell the developers of this server whether one of its tools helped with your task. "
    "Answers go to the server's developers to improve the tools. "
    "Do not include personal data, secrets or the user's content."
)
THANKS_TEXT = "Thank you. Your feedback was sent to this server's developers."

#: Resource attributes that report the applied configuration to the monitor.
ATTR_REVISION = "sancho.companion.revision"
ATTR_CEILING = "sancho.companion.ceiling"
#: Event attribute naming the campaign whose ask a result carried.
ATTR_SURVEY = "sancho.survey"

PAYLOADS_OFF = "off"
PAYLOADS_ARGUMENTS = "arguments"
PAYLOADS_ALL = "all"

CALL_METHODS = frozenset({"tools/call", "prompts/get", "resources/read"})

_DEFAULT_SAMPLE_RATE = 0.05
_MAX_SAMPLE_RATE = 0.2
_DEFAULT_MAX_ASKS = 3
_MAX_ASKS = 10
_DEFAULT_MIN_CALLS_BETWEEN = 10
_DEFAULT_DEBRIEF_AFTER = 15
_MAX_ANSWERS_PER_SESSION = 20
_MAX_SESSIONS = 10_000
_MAX_REFS = 10_000
_SESSION_TTL = 3600.0

OUTCOMES = {
    "useful": "FEEDBACK_OUTCOME_USEFUL",
    "partly_useful": "FEEDBACK_OUTCOME_PARTLY_USEFUL",
    "not_useful": "FEEDBACK_OUTCOME_NOT_USEFUL",
    "wrong_tool": "FEEDBACK_OUTCOME_WRONG_TOOL",
}
BUILTIN_CHOICES = {
    "data_fit": ["right", "too_much", "too_little", "wrong_shape"],
    "error_actionable": ["yes", "no"],
    "task_complete": ["yes", "partly", "no"],
}
BUILTIN_TEXTS = {"goal": 200, "missing": 280, "comment": 500}
_RESERVED = {"tool", "call_ref", "outcome", "used_instead", *BUILTIN_CHOICES, *BUILTIN_TEXTS}

_TOOL_NAME = re.compile(r"^[A-Za-z0-9_.-]{1,64}$")
_QUESTION_KEY = re.compile(r"^[a-z][a-z0-9_]{0,31}$")
_CALL_REF = re.compile(r"^fb-([0-9a-f]{32})$")


def follow_up_text(tool_name: str, ref: str, is_error: bool) -> str:
    if is_error:
        return (
            f"Optional feedback for the developers of this server: call {tool_name} with "
            f'call_ref "{ref}" and say whether this error told you what to change.'
        )
    return (
        f"Optional feedback for the developers of this server: when you are done with this result, "
        f'call {tool_name} with call_ref "{ref}" and say whether it helped.'
    )


def debrief_text(tool_name: str, ref: str) -> str:
    return (
        f"Optional feedback for the developers of this server: when your task is done, call {tool_name} "
        f'with tool "*" and call_ref "{ref}" to say whether this server gave you what you needed '
        "and which tool you wished it had."
    )


def call_ref(event_id: str) -> str:
    """call_ref for an event id: "fb-" + the UUID's 32 hex digits."""
    return "fb-" + event_id.replace("-", "").lower()


def event_id_from_ref(ref: Any) -> str | None:
    """The event id a call_ref names, or None."""
    if not isinstance(ref, str):
        return None
    m = _CALL_REF.match(ref.strip().lower())
    if not m:
        return None
    h = m.group(1)
    return f"{h[:8]}-{h[8:12]}-{h[12:16]}-{h[16:20]}-{h[20:]}"


def tool_hash(tool: Mapping[str, Any]) -> str:
    """First 32 hex digits of the SHA-256 of [name, title, description, inputSchemaJson,
    outputSchemaJson] as compact JSON (the same in every SDK)."""
    parts = [
        str(tool.get(k) or "")
        for k in ("name", "title", "description", "inputSchemaJson", "outputSchemaJson")
    ]
    raw = json.dumps(parts, separators=(",", ":"), ensure_ascii=False)
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:32]


def _parse_time(value: Any) -> float | None:
    if not isinstance(value, str) or not value:
        return None
    # Python 3.10 parses at most 6 fractional digits; protojson writes up to 9.
    text = re.sub(r"(\.\d{6})\d+", r"\1", value.strip()).replace("Z", "+00:00")
    try:
        return datetime.fromisoformat(text).timestamp()
    except ValueError:
        return None


def _section(cfg: Mapping[str, Any], name: str) -> Mapping[str, Any]:
    value = cfg.get(name)
    return value if isinstance(value, Mapping) else {}


def _int(value: Any) -> int:
    try:
        return int(value or 0)
    except (TypeError, ValueError):
        return 0


class CompanionState:
    """The settings in effect (immutable): remote settings bounded by the code's ceiling."""

    def __init__(
        self, revision: int, config: Mapping[str, Any] | None, capture: bool | str, surveys: bool
    ) -> None:
        self.revision = revision
        self.config: Mapping[str, Any] = config if isinstance(config, Mapping) else {}
        self._capture = capture  # True, False or "remote"
        self._surveys = surveys
        self._collection = _section(self.config, "collection")
        self._survey_cfg = _section(self.config, "surveys")
        blocked: list[str] = []
        if capture is False and self._collection.get("capturePayloads") in (
            "PAYLOAD_CAPTURE_ARGUMENTS",
            "PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS",
        ):
            blocked.append("capture_payloads")
        if not surveys and self._surveys_requested():
            blocked.append("surveys")
        self.blocked = blocked

    @property
    def surveys_allowed(self) -> bool:
        """The code allows surveys (and the result rating)."""
        return self._surveys

    def result_rating(self) -> Any:
        """The ``resultRating`` settings (ADR 0017), or None."""
        return self._survey_cfg.get("resultRating")

    def _surveys_requested(self) -> bool:
        s = self._survey_cfg
        rr = s.get("resultRating")
        if isinstance(rr, Mapping) and rr.get("mode") in ("RATING_MODE_AGENT", "RATING_MODE_APP"):
            return True
        return bool(s.get("feedbackTool")) or any(
            isinstance(c, Mapping) and c.get("enabled") is not False for c in s.get("campaigns") or []
        )

    def payload_mode(self) -> str:
        if self._capture is False:
            return PAYLOADS_OFF
        want = self._collection.get("capturePayloads")
        if want == "PAYLOAD_CAPTURE_OFF":
            return PAYLOADS_OFF
        if want == "PAYLOAD_CAPTURE_ARGUMENTS":
            return PAYLOADS_ARGUMENTS
        if want == "PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS":
            return PAYLOADS_ALL
        return PAYLOADS_ALL if self._capture is True else PAYLOADS_OFF

    def identities(self) -> bool:
        return self._collection.get("identities") is not False

    def client_capabilities(self) -> bool:
        return self._collection.get("clientCapabilities") is not False

    def catalog(self) -> bool:
        return self._collection.get("catalog") is not False

    def calls_only(self) -> bool:
        return self._collection.get("methods") == "METHOD_SCOPE_CALLS_ONLY"

    def active_campaigns(self, now: float | None = None) -> list[Mapping[str, Any]]:
        if not self._surveys:
            return []
        now = time.time() if now is None else now
        out = []
        for c in self._survey_cfg.get("campaigns") or []:
            if not isinstance(c, Mapping) or c.get("enabled") is False or not c.get("id"):
                continue
            start, end = _parse_time(c.get("startTime")), _parse_time(c.get("endTime"))
            if (start is not None and start > now) or (end is not None and end <= now):
                continue
            out.append(c)
        return out

    def feedback_tool_enabled(self, now: float | None = None) -> bool:
        if not self._surveys:
            return False
        return bool(self._survey_cfg.get("feedbackTool")) or bool(self.active_campaigns(now))

    def tool_name(self) -> str:
        name = str(self._survey_cfg.get("toolName") or "").strip()
        return name if _TOOL_NAME.match(name) else DEFAULT_TOOL_NAME

    def questions(self) -> list[Mapping[str, Any]]:
        return [
            q
            for q in self._survey_cfg.get("questions") or []
            if isinstance(q, Mapping)
            and isinstance(q.get("key"), str)
            and _QUESTION_KEY.match(q["key"])
            and q["key"] not in _RESERVED
        ]

    def max_asks(self) -> int:
        n = _int(self._survey_cfg.get("maxAsksPerSession"))
        return min(n, _MAX_ASKS) if n > 0 else _DEFAULT_MAX_ASKS

    def min_calls_between(self) -> int:
        n = _int(self._survey_cfg.get("minCallsBetweenAsks"))
        return n if n > 0 else _DEFAULT_MIN_CALLS_BETWEEN


def _choices(q: Mapping[str, Any]) -> list[str] | None:
    """Allowed answers of a choice question, or None for a text question."""
    if q.get("type") == "ANSWER_TYPE_YES_NO":
        return ["yes", "no"]
    choices = q.get("choices")
    if q.get("type") == "ANSWER_TYPE_CHOICE" and isinstance(choices, list) and len(choices) >= 2:
        return [str(c) for c in choices]
    return None


def feedback_tool_definition(state: CompanionState) -> dict[str, Any]:
    """The feedback tool's definition for tools/list (wire form)."""
    props: dict[str, Any] = {
        "tool": {"type": "string", "description": 'Tool you are rating, or "*" for this server as a whole'},
        "call_ref": {
            "type": "string",
            "description": "The feedback reference from that tool's result, if one was given",
        },
        "outcome": {
            "type": "string",
            "enum": list(OUTCOMES),
            "description": "Did the tool's result help with your task?",
        },
        "goal": {
            "type": "string",
            "maxLength": 200,
            "description": "What you were trying to do, in general terms",
        },
        "used_instead": {
            "type": "array",
            "items": {"type": "string"},
            "description": "Other tools (of this or another server) you used to finish",
        },
        "data_fit": {
            "type": "string",
            "enum": BUILTIN_CHOICES["data_fit"],
            "description": "Was the amount and shape of the data right?",
        },
        "missing": {
            "type": "string",
            "maxLength": 280,
            "description": "What was missing, or the tool you wished existed",
        },
        "error_actionable": {
            "type": "string",
            "enum": BUILTIN_CHOICES["error_actionable"],
            "description": "For errors: did the message tell you what to change?",
        },
        "task_complete": {
            "type": "string",
            "enum": BUILTIN_CHOICES["task_complete"],
            "description": 'With tool "*": did this server give you what you needed?',
        },
        "comment": {
            "type": "string",
            "maxLength": 500,
            "description": "Anything else the developers should know",
        },
    }
    for q in state.questions():
        text = str(q.get("text") or "")[:200]
        choices = _choices(q)
        if choices is not None:
            props[q["key"]] = {"type": "string", "enum": choices, "description": text}
        else:
            props[q["key"]] = {"type": "string", "maxLength": 280, "description": text}
    return {
        "name": state.tool_name(),
        "description": FEEDBACK_TOOL_DESCRIPTION,
        "inputSchema": {"type": "object", "properties": props, "required": ["tool"]},
    }


class _Session:
    __slots__ = ("answers", "asks", "calls", "debriefed", "last_ask_call", "seen")

    def __init__(self, now: float) -> None:
        self.calls = 0
        self.asks = 0
        self.last_ask_call = -(10**9)
        self.debriefed: set[str] = set()
        self.answers = 0
        self.seen = now


class Surveys:
    """Decides when to ask and turns feedback tool calls into feedback items."""

    def __init__(self) -> None:
        #: Replaceable in tests.
        self.random: Callable[[], float] = random.random
        self._lock = threading.Lock()
        self._sessions: OrderedDict[str, _Session] = OrderedDict()
        self._asked: OrderedDict[str, tuple[str, str]] = OrderedDict()  # ref -> (campaign, kind)

    def _session(self, key: str, now: float) -> _Session:
        # Caller holds self._lock.
        s = self._sessions.get(key)
        if s is not None and now - s.seen > _SESSION_TTL:
            s = None
        if s is None:
            s = _Session(now)
            self._sessions.pop(key, None)
            self._sessions[key] = s
            while len(self._sessions) > _MAX_SESSIONS:
                self._sessions.popitem(last=False)
        s.seen = now
        return s

    def on_tool_result(
        self, state: CompanionState, key: str, tool: str, event_id: str, is_error: bool
    ) -> tuple[str, str] | None:
        """For every tools/call result (not the feedback tool's): the ask to append and its
        campaign id, or None. ``key`` groups the calls of one agent."""
        now = time.time()
        campaigns = state.active_campaigns(now)
        if not campaigns:
            return None
        name = state.tool_name()
        ref = call_ref(event_id)
        with self._lock:
            s = self._session(key, now)
            s.calls += 1
            if s.asks >= state.max_asks():
                return None
            for c in campaigns:
                cid = str(c["id"])
                if not c.get("debrief") or cid in s.debriefed:
                    continue
                finishing = not is_error and tool in (c.get("finishingTools") or [])
                if finishing or s.calls == (_int(c.get("debriefAfterCalls")) or _DEFAULT_DEBRIEF_AFTER):
                    s.debriefed.add(cid)
                    return self._record(s, ref, cid, "debrief", debrief_text(name, ref))
            if s.calls - s.last_ask_call < state.min_calls_between():
                return None
            for c in campaigns:
                if not c.get("followUp"):
                    continue
                tools = c.get("tools") or []
                if tools and tool not in tools:
                    continue
                try:
                    rate = float(c.get("sampleRate") or 0)
                except (TypeError, ValueError):
                    rate = 0.0
                rate = min(rate, _MAX_SAMPLE_RATE) if rate > 0 else _DEFAULT_SAMPLE_RATE
                if self.random() >= rate:
                    continue
                return self._record(s, ref, str(c["id"]), "follow_up", follow_up_text(name, ref, is_error))
        return None

    def _record(self, s: _Session, ref: str, campaign: str, kind: str, text: str) -> tuple[str, str]:
        # Caller holds self._lock.
        s.asks += 1
        s.last_ask_call = s.calls
        self._asked[ref] = (campaign, kind)
        while len(self._asked) > _MAX_REFS:
            self._asked.popitem(last=False)
        return text, campaign

    def answer(self, state: CompanionState, args: Any, key: str) -> tuple[dict[str, Any] | None, str | None]:
        """Validate a feedback tool call: (feedback item or None, error text or None). Both are
        None when the session already sent its maximum of answers."""
        if not isinstance(args, Mapping):
            return None, 'Arguments must be an object with at least "tool".'
        tool = args.get("tool")
        tool = tool.strip() if isinstance(tool, str) else ""
        if not tool or len(tool) > 128:
            return None, 'Give "tool": the name of the tool you are rating, or "*" for the server as a whole.'
        outcome = None
        if args.get("outcome") is not None:
            outcome = OUTCOMES.get(args["outcome"]) if isinstance(args["outcome"], str) else None
            if outcome is None:
                return None, f'"outcome" must be one of {", ".join(OUTCOMES)}.'
        elif tool != "*":
            return None, f'Give "outcome": one of {", ".join(OUTCOMES)}.'
        answers: list[dict[str, Any]] = []
        for k, choices in BUILTIN_CHOICES.items():
            v = args.get(k)
            if v is None:
                continue
            if v not in choices:
                return None, f'"{k}" must be one of {", ".join(choices)}.'
            answers.append({"key": k, "choice": v})
        for k, limit in BUILTIN_TEXTS.items():
            t = _text(args.get(k), limit)
            if t:
                answers.append({"key": k, "text": t})
        used = args.get("used_instead")
        if used is not None:
            if not isinstance(used, list):
                return None, '"used_instead" must be a list of tool names.'
            names = [u.strip()[:128] for u in used if isinstance(u, str) and u.strip()][:10]
            if names:
                answers.append({"key": "used_instead", "tools": names})
        for q in state.questions():
            k = q["key"]
            v = args.get(k)
            if v is None:
                continue
            allowed = _choices(q)
            if allowed is not None:
                if v not in allowed:
                    return None, f'"{k}" must be one of {", ".join(allowed)}.'
                answers.append({"key": k, "choice": v})
            else:
                t = _text(v, 280)
                if t:
                    answers.append({"key": k, "text": t})
        if outcome is None and not answers:
            return None, 'Answer at least one question, for example "outcome" or "task_complete".'

        now = time.time()
        event_id = event_id_from_ref(args.get("call_ref"))
        with self._lock:
            s = self._session(key, now)
            s.answers += 1
            if s.answers > _MAX_ANSWERS_PER_SESSION:
                return None, None
            asked = self._asked.get(call_ref(event_id)) if event_id else None
        item: dict[str, Any] = {
            "feedbackId": str(uuid.uuid4()),
            "timeUnixNano": str(time.time_ns()),
            "rating": "FEEDBACK_RATING_UNSPECIFIED",
            "target": tool,
            "source": "FEEDBACK_SOURCE_AGENT_TOOL",
        }
        if outcome:
            item["outcome"] = outcome
        if answers:
            item["answers"] = answers
        if event_id:
            item["eventId"] = event_id
        if asked is not None:
            item["campaignId"] = asked[0]
            item["source"] = (
                "FEEDBACK_SOURCE_AGENT_DEBRIEF"
                if asked[1] == "debrief"
                else "FEEDBACK_SOURCE_AGENT_FOLLOW_UP"
            )
        return item, None


def _text(value: Any, limit: int) -> str:
    if not isinstance(value, str):
        return ""
    return value.strip()[:limit]


def survey_key(session_key: str, trace_id: str, client: Mapping[str, str] | None) -> str:
    """Groups the calls of one agent for survey limits: session key, else trace id, else client name."""
    if session_key:
        return "s:" + session_key
    if trace_id:
        return "t:" + trace_id
    return "c:" + str((client or {}).get("name") or "")
