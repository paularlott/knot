# knot.event - Event library for Knot
#
# emit(): available in space-side scripts, MCP tool execution, and external
#         standalone scripts. In a space it delivers via the local agent and
#         is space-aware; elsewhere it sends via knot.apiclient to
#         /api/events/emit as a user-scoped event.
# Server-side sink scripts: provides get_* accessors and metadata functions
#                            (registered as the Go knot.event library there).
#
# Usage (emit):
#   import knot.event
#   knot.event.emit("myapp.deployed", {"version": "1.0"})
#
# Usage (server-side, sink scripts):
#   import knot.event
#   version = knot.event.get_string("version", "")

import json
import requests


def _agent_port():
    """The port of the space agent's local API, or "" outside a space.

    The agent exports KNOT_API_PORT to everything it runs and starts. A
    process it did not start (docker exec, cron) finds the agent by its
    command socket and uses the default port. Server-side scripts have no
    os module: they are never in a space.
    """
    try:
        import os
    except Exception:
        return ""
    port = os.environ.get("KNOT_API_PORT", "")
    if port:
        return port
    home = os.environ.get("HOME", "")
    if home and os.path.exists(home + "/.knot/agent.sock"):
        return "12201"
    return ""


def emit(event_type, payload=None):
    """Emit a custom event.

    The 'custom.' prefix is prepended automatically.

    When running inside a space (any script or process in it, restricted
    or not) the event is delivered via the local agent and associated with
    the originating space. Everywhere else (MCP tool execution, scripts
    outside a space) it is sent to the server's /api/events/emit endpoint
    via knot.apiclient as a user-scoped event (no space).

    Args:
        event_type: The event type string (without 'custom.' prefix).
        payload: Optional dict payload to include with the event.

    Returns:
        True if the event was accepted.

    Raises:
        Exception if delivery fails, with the reason the agent gives (in a
        restricted space whose template does not enable events, the
        server's refusal).
    """
    if payload is None:
        payload = {}

    # Inside a space: deliver via the local agent (space-aware).
    port = _agent_port()
    if port:
        url = "http://127.0.0.1:" + port + "/event"

        resp = requests.post(
            url,
            headers={"Content-Type": "application/json"},
            data=json.dumps({"type": event_type, "payload": payload}),
        )

        if resp.status_code < 200 or resp.status_code > 299:
            # The agent's answer says why, e.g. the server's refusal in a
            # restricted space whose template does not enable events.
            reason = resp.text.strip()
            if reason:
                raise Exception("failed to emit event (agent returned HTTP " + str(resp.status_code) + "): " + reason)
            raise Exception("failed to emit event: agent returned HTTP " + str(resp.status_code))

        return True

    # Outside a space (MCP tool execution, scripts run elsewhere): deliver
    # via knot.apiclient (the loopback transport in embedded contexts, real
    # HTTP externally).
    # The server sets a nil space id for these user-scoped events.
    import knot.apiclient as api

    api.post("/api/events/emit", {"type": event_type, "payload": payload})
    return True
