"""Built-in result rating (ADR 0017): the agent companion's feedback tool in its simple
"rate a result" form. Switched on in the Sancho settings or with ``Options.agent_feedback``;
one tool per server either way."""

from __future__ import annotations

import re
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any

from ._companion import event_id_from_ref

#: ``_meta`` key holding the event id of a tools/call result, for the server's own UI.
RESULT_ID_META = "io.sancho/eventId"
DEFAULT_RATE_TOOL_NAME = "rate_result"
RATE_TOOL_TITLE = "Rate a result"
RATED_TEXT = "Thanks, recorded."
NOT_RATED_TEXT = "Not recorded."
MAX_REASON_CHARS = 300

_NAME = re.compile(r"^[A-Za-z0-9_.-]{1,64}$")
_UUID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
_TRUE = {"1", "true", "yes", "on"}


@dataclass(frozen=True)
class AgentFeedback:
    """Built-in result rating, set in code (the Sancho settings override it when they set a
    mode; ``surveys=False`` keeps it off)."""

    #: Ask the model to rate results: the tool is visible to the model, each result ends with
    #: a ``Result ID: …`` line and the server instructions get one paragraph about it.
    agent: bool = False
    #: Offer the tool even with ``agent=False``, for the server's own UI only (hidden from
    #: the model with ``_meta.ui.visibility = ["app"]``).
    tool: bool = False
    #: Name of the tool (default ``rate_result``).
    tool_name: str | None = None
    #: Paragraph appended to the server instructions; ``False`` adds none.
    instructions: str | bool | None = None
    #: With ``agent=True``, add the ``Result ID: …`` line to results. ``_meta`` always has it.
    result_id_in_text: bool = True


@dataclass(frozen=True)
class Rating:
    """How the result rating runs."""

    mode: str  # "agent" or "app"
    tool_name: str
    instructions: str | None
    result_id_in_text: bool


def default_instructions(tool_name: str) -> str:
    return (
        f"Feedback: after answering from a result of this server, call {tool_name} once for it with "
        "the result ID on its last line: positive if it gave what the user needed, negative if it "
        "didn't, with a short reason and no personal details. There is no need to mention the "
        "rating in the answer."
    )


def resolve_agent_feedback(option: AgentFeedback | bool | None, env: str | None) -> Rating | None:
    """The code option, else ``SANCHO_AGENT_FEEDBACK`` (on/off). None: off."""
    if option is True:
        option = AgentFeedback(agent=True)
    elif option is None or option is False:
        if option is None and env is not None and env.strip().lower() in _TRUE:
            option = AgentFeedback(agent=True)
        else:
            return None
    if not isinstance(option, AgentFeedback) or not (option.agent or option.tool):
        return None
    name = (option.tool_name or "").strip()
    if not _NAME.match(name):
        name = DEFAULT_RATE_TOOL_NAME
    instructions: str | None = None
    if option.agent and option.instructions is not False:
        text = option.instructions.strip() if isinstance(option.instructions, str) else ""
        instructions = text or default_instructions(name)
    return Rating(
        mode="agent" if option.agent else "app",
        tool_name=name,
        instructions=instructions,
        result_id_in_text=option.agent and option.result_id_in_text is not False,
    )


def effective_rating(remote: Any, local: Rating | None, surveys_allowed: bool) -> Rating | None:
    """The Sancho settings when they set a mode (unless the code turned surveys off), else the
    code option. Unset remote fields fall back to the code option."""
    if not surveys_allowed or not isinstance(remote, Mapping):
        return local
    mode = remote.get("mode")
    if mode == "RATING_MODE_OFF":
        return None
    if mode not in ("RATING_MODE_AGENT", "RATING_MODE_APP"):
        return local
    agent = mode == "RATING_MODE_AGENT"
    remote_name = str(remote.get("toolName") or "").strip()
    fallback = local.tool_name if local else DEFAULT_RATE_TOOL_NAME
    name = remote_name if _NAME.match(remote_name) else fallback
    local_agent = local is not None and local.mode == "agent"
    instructions: str | None = None
    if agent:
        text = remote.get("instructions")
        if isinstance(text, str):
            instructions = text.strip() or None
        elif not local_agent or local.instructions == default_instructions(local.tool_name):  # type: ignore[union-attr]
            instructions = default_instructions(name)
        else:
            instructions = local.instructions  # type: ignore[union-attr]
    in_text = remote.get("resultIdInText")
    if not agent:
        result_id_in_text = False
    elif isinstance(in_text, bool):
        result_id_in_text = in_text
    else:
        result_id_in_text = local.result_id_in_text if local_agent else True  # type: ignore[union-attr]
    return Rating("agent" if agent else "app", name, instructions, result_id_in_text)


_ANNOTATIONS = {
    "title": RATE_TOOL_TITLE,
    "readOnlyHint": False,
    "destructiveHint": False,
    "idempotentHint": True,
    "openWorldHint": False,
}

RATING_PROPERTIES: dict[str, Any] = {
    "result_id": {"type": "string", "description": "ID of the rated result"},
    "rating": {
        "type": "string",
        "enum": ["positive", "negative"],
        "description": "Did the result give the user what they needed?",
    },
    "reason": {
        "type": "string",
        "maxLength": MAX_REASON_CHARS,
        "description": "Optional short reason, without personal details",
    },
    "from_view": {"type": "boolean", "description": "Set by the server's own view, not by the model"},
}


def rate_tool_definition(r: Rating) -> dict[str, Any]:
    where = (
        "The result ID is the last line of each result."
        if r.mode == "agent"
        else f'The result ID is in each result\'s _meta "{RESULT_ID_META}".'
    )
    d: dict[str, Any] = {
        "name": r.tool_name,
        "title": RATE_TOOL_TITLE,
        "description": "Records whether a result gave the user what they needed: positive or negative, "
        f"with an optional short reason. {where}",
        "inputSchema": {
            "type": "object",
            "properties": RATING_PROPERTIES,
            "required": ["result_id", "rating"],
        },
        "annotations": dict(_ANNOTATIONS),
    }
    if r.mode == "app":
        d["_meta"] = {"ui": {"visibility": ["app"]}}
    return d


def with_rating_properties(survey_def: Mapping[str, Any], name: str) -> dict[str, Any]:
    """The survey tool with the rating properties: one tool takes both. Nothing is required."""
    schema = survey_def.get("inputSchema") or {}
    props = {**RATING_PROPERTIES, **(schema.get("properties") or {})}
    return {
        **survey_def,
        "name": name,
        "inputSchema": {"type": "object", "properties": props},
        "annotations": {**_ANNOTATIONS, "title": "Rate a result or tool"},
    }


def event_id_of_result(value: Any) -> str | None:
    """The event id a result_id names (the id itself, or a call_ref)."""
    if not isinstance(value, str):
        return None
    v = value.strip().lower()
    if _UUID.match(v):
        return v
    return event_id_from_ref(v)


def parse_rating(args: Any) -> tuple[dict[str, Any] | None, str | None] | None:
    """``(rating, None)``, ``(None, problem)``, or None when ``args`` are not a rating."""
    if not isinstance(args, Mapping) or "rating" not in args:
        return None
    rating = args.get("rating")
    if rating not in ("positive", "negative"):
        return None, '"rating" must be "positive" or "negative".'
    event_id = event_id_of_result(args.get("result_id"))
    if not event_id:
        return None, 'Give "result_id": the result ID of the rated result.'
    reason = args.get("reason")
    reason = reason.strip()[:MAX_REASON_CHARS] if isinstance(reason, str) else ""
    return {
        "eventId": event_id,
        "rating": rating,
        "reason": reason,
        "fromView": args.get("from_view") is True,
    }, None
