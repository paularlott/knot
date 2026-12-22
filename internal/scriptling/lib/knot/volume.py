# knot.volume - Volume management library for Knot server
#
# This library provides functions for managing volumes in Knot.
# Requires knot.apiclient to be configured first.
#
# Usage:
#   import knot.apiclient
#   import knot.volume
#
#   knot.apiclient.configure("https://knot.example.com", "your-token")
#   volumes = knot.volume.list()

import knot.apiclient as api
import urllib.parse


def _enc(s):
    """URL-encode a path segment for safe interpolation into a URL."""
    return urllib.parse.quote(str(s), safe='')

def list():
    """List all volumes.

    Returns:
        A list of volume dicts, each containing:
        - id: Volume ID
        - name: Volume name
        - active: Boolean indicating if volume is active
        - zone: Zone name where volume is running
        - node_id: ID of the node the volume is assigned to
        - node_hostname: Hostname of the node the volume is assigned to
        - platform: Platform type

    Raises:
        Exception if not configured or on API error
    """
    response = api.get("/api/volumes")

    result = []
    for vol in response.get("volumes") or []:
        result.append({
            "id": vol.get("volume_id"),
            "name": vol.get("name"),
            "active": vol.get("active", False),
            "zone": vol.get("zone", ""),
            "node_id": vol.get("node_id", ""),
            "node_hostname": vol.get("node_hostname", ""),
            "platform": vol.get("platform", "")
        })

    return result


def get(volume_id):
    """Get detailed information about a volume.

    Args:
        volume_id: Volume name or ID

    Returns:
        A dict containing volume details:
        - id: Volume ID
        - name: Volume name
        - definition: Volume definition YAML
        - active: Boolean indicating if volume is active
        - zone: Zone name
        - node_id: ID of the node the volume is assigned to
        - node_hostname: Hostname of the node the volume is assigned to
        - platform: Platform type

    Raises:
        Exception if not configured or on API error
    """
    response = api.get(f"/api/volumes/{_enc(volume_id)}")

    return {
        "id": response.get("volume_id"),
        "name": response.get("name"),
        "definition": response.get("definition", ""),
        "active": response.get("active", False),
        "zone": response.get("zone", ""),
        "node_id": response.get("node_id", ""),
        "node_hostname": response.get("node_hostname", ""),
        "platform": response.get("platform", "")
    }


def nodes(platform):
    """List available nodes for a given platform.

    Args:
        platform: Platform type (e.g., "docker", "podman", "apple", "container")

    Returns:
        A list of node dicts, each containing:
        - node_id: Node ID
        - hostname: Node hostname

    Raises:
        Exception if not configured or on API error
    """
    response = api.get(f"/api/volumes/nodes?platform={_enc(platform)}")

    return [{
        "node_id": n.get("node_id"),
        "hostname": n.get("hostname", "")
    } for n in response or []]


def validate(platform, definition):
    """Validate a volume definition without saving it."""
    return api.post("/api/volumes/validate", {
        "platform": platform,
        "definition": definition
    })


def create(name, definition, platform="", node_id=""):
    """Create a new volume.

    Args:
        name: Volume name
        definition: Volume definition YAML
        platform: Platform type (e.g., "docker", "podman", "nomad")
        node_id: Node ID to assign the volume to (optional, auto-selects if omitted)

    Returns:
        The new volume ID

    Raises:
        Exception if not configured or on API error
    """
    body = {
        "name": name,
        "definition": definition,
        "platform": platform,
        "node_id": node_id
    }

    response = api.post("/api/volumes", body)
    return response.get("volume_id")


def update(volume_id, name=None, definition=None, platform=None, node_id=None):
    """Update volume properties.

    Args:
        volume_id: Volume name or ID
        name: New name (optional)
        definition: New definition YAML (optional)
        platform: New platform type (optional)
        node_id: New node ID (optional, only changeable when volume is stopped)

    Returns:
        True if successful

    Raises:
        Exception if not configured or on API error
    """
    current = api.get(f"/api/volumes/{_enc(volume_id)}")

    body = {
        "name": name if name is not None else current.get("name"),
        "definition": definition if definition is not None else current.get("definition", ""),
        "platform": platform if platform is not None else current.get("platform", ""),
        "node_id": node_id if node_id is not None else current.get("node_id", "")
    }

    api.put(f"/api/volumes/{_enc(volume_id)}", body)
    return True


def delete(volume_id):
    """Delete a volume.

    Args:
        volume_id: Volume name or ID

    Returns:
        True if successful

    Raises:
        Exception if not configured or on API error
    """
    api.delete(f"/api/volumes/{_enc(volume_id)}")
    return True


def start(volume_id):
    """Start a volume.

    Args:
        volume_id: Volume name or ID

    Returns:
        True if successful

    Raises:
        Exception if not configured or on API error
    """
    api.post(f"/api/volumes/{_enc(volume_id)}/start")
    return True


def stop(volume_id):
    """Stop a volume.

    Args:
        volume_id: Volume name or ID

    Returns:
        True if successful

    Raises:
        Exception if not configured or on API error
    """
    api.post(f"/api/volumes/{_enc(volume_id)}/stop")
    return True


def is_running(volume_id):
    """Check if a volume is running.

    Args:
        volume_id: Volume name or ID

    Returns:
        True if the volume is active, False otherwise

    Raises:
        Exception if not configured or on API error
    """
    vol = get(volume_id)
    return vol.get("active", False)
