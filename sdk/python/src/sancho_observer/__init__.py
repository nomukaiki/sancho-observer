"""Sancho SDK for Python: records one event per MCP request and exports them in batches.

Quick start::

    from mcp.server.mcpserver import MCPServer  # or: from mcp.server.fastmcp import FastMCP
    import sancho_observer

    mcp = MCPServer("issue-tracker")
    sancho_observer.instrument(mcp)

Configuration comes from ``SANCHO_TOKEN`` and ``SANCHO_ENDPOINT`` (see :class:`Options`).
Without a token the SDK does nothing at all.
"""

from __future__ import annotations

from ._client import Client, _shutdown_all, current_event_id, feedback
from ._config import Options
from ._events import capability_keys
from ._identity import IdentifyContext, Identity, hash_identity, set_identity
from ._instrument import SanchoMiddleware, instrument
from ._rating import RESULT_ID_META, AgentFeedback
from ._version import __version__

__all__ = [
    "RESULT_ID_META",
    "AgentFeedback",
    "Client",
    "IdentifyContext",
    "Identity",
    "Options",
    "SanchoMiddleware",
    "__version__",
    "capability_keys",
    "current_event_id",
    "feedback",
    "hash_identity",
    "instrument",
    "set_identity",
    "shutdown",
]


def shutdown() -> None:
    """Flush (best effort, bounded) and stop every client in this process. Also runs at exit."""
    _shutdown_all()
