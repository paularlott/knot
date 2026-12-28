# knot.server - Server information library for Knot server

import knot.apiclient as api
import urllib.parse


def info():
    """Get server-wide information.

    Returns a dict with:
    - wildcard_domain - the server's wildcard domain for space web-port URLs
      (e.g. "*.knot.example.com"); empty when none is configured.
    - user_domain - the domain of per-user hosts, <name>.<user>.<user domain>,
      in the same form; the wildcard domain unless the server sets another,
      and empty when it serves no per-user hosts.
    - tunnel_domain - the server's tunnel domain as a dot-prefixed suffix
      (e.g. ".tunnel.example.com") that appends straight after a tunnel
      name; empty when none is configured.
    """
    response = api.get("/api/server-info")
    return {
        "version": response.get("version", ""),
        "wildcard_domain": response.get("wildcard_domain", ""),
        "user_domain": response.get("user_domain", ""),
        "tunnel_domain": response.get("tunnel_domain", "")
    }


def ping():
    """Check the server is reachable and the credentials work.

    Returns:
        A dict containing:
        - status: True
        - version: The server's knot version
        - zone: The zone of the server that answered

    Raises:
        Exception if the server cannot be reached or refuses the credentials
    """
    response = api.get("/api/ping")
    return {
        "status": response.get("status", False),
        "version": response.get("version", ""),
        "zone": response.get("zone", ""),
    }


def cluster_info():
    """List the servers of the cluster. Needs the view cluster info permission.

    Returns:
        A list of dicts sorted by address, one per server node, each containing:
        - id: Node ID
        - address: Advertised cluster address
        - state: Gossip state, e.g. "alive", "suspect", "dead"
        - leader: True for the leader of its zone; no node has it while the
          zone has no leader, nor on a server that isn't in a cluster
        - zone: The node's zone
        - hostname: The node's hostname
        - allocated_spaces: Number of spaces assigned to the node
        - running_spaces: Number of those spaces deployed
        - runtimes: Runtimes the node offers, e.g. ["docker", "kvm"],
          as it gossips them
        - restricted: Runtimes the node can run restricted spaces
          on, e.g. ["docker", "kvm"] on Linux or ["apple"] on macOS; empty
          when it can run none
        - metadata: All gossip metadata of the node, as strings

    Raises:
        Exception if you lack the permission, or on API error
    """
    response = api.get("/api/cluster-info")
    result = []
    for node in response or []:
        meta = node.get("metadata") or {}
        runtimes = meta.get("runtimes", "")
        restricted = meta.get("restricted", "")
        result.append({
            "id": node.get("id", ""),
            "address": node.get("address", ""),
            "state": node.get("state", ""),
            "leader": node.get("leader", False),
            "zone": meta.get("zone", ""),
            "hostname": meta.get("hostname", ""),
            "allocated_spaces": int(meta.get("allocated_spaces", "0") or 0),
            "running_spaces": int(meta.get("running_spaces", "0") or 0),
            "runtimes": runtimes.split(",") if runtimes else [],
            "restricted": restricted.split(",") if restricted else [],
            "metadata": meta,
        })
    return result


def search(query):
    """Search everything the current user may see by name, as the web UI's
    command palette does.

    Matching is a case-insensitive substring match on each entity's name;
    each group holds at most 5 hits. Admin entities appear only with the
    matching manage permission; scripts, skills and commands are your own
    plus the global ones you may see; MCP servers and tokens are only your
    own.

    Args:
        query: Text to look for

    Returns:
        A dict containing the query and one list per entity type: pages,
        spaces, templates, variables, volumes, stacks, scripts, skills,
        commands, mcp_servers, event_sinks, users, groups, roles and tokens.
        Each list holds dicts with id, name and description (description
        may be absent); a type with no hits has an empty list.

    Raises:
        Exception if not configured or on API error
    """
    response = api.get("/api/search?q=" + urllib.parse.quote(str(query), safe=''))
    result = {"query": response.get("query", query)}
    for group in ("pages", "spaces", "templates", "variables", "volumes", "stacks",
                  "scripts", "skills", "commands", "mcp_servers", "event_sinks",
                  "users", "groups", "roles", "tokens"):
        result[group] = response.get(group) or []
    return result


def plugins():
    """List the loaded server plugins and what each provides. Needs the
    manage roles permission; raises when no plugins are loaded (the endpoint
    exists only while plugins are present).

    Returns:
        A dict containing:
        - count: Number of loaded plugins
        - plugins: List of dicts, each with name, version, description,
          permissions (list of {id, label}), menus, pages, peers, mcp_tools
          (list of {name, description, handler, permission, parameters}),
          handlers (list of {handler, permission}), field_handlers (list of
          {id, label, permission}) and libs (list of {name, version})
        - failed: Plugins that did not load, each {name, path, reason}
        - warnings: Load warnings, as strings

    Raises:
        Exception if no plugins are loaded, you lack the permission, or on API error
    """
    response = api.get("/api/plugins")
    return {
        "count": response.get("count", 0),
        "plugins": response.get("plugins") or [],
        "failed": response.get("failed") or [],
        "warnings": response.get("warnings") or [],
    }


# The first label of a space's web host, <user>--<name>--<port>, is kept
# within the 63 characters DNS allows a label, as the server does.
_MAX_LABEL = 63
_HASH_LEN = 8


def _name_hash(name):
    """FNV-1a, 32 bits, of the name lowercased, in hex."""
    h = 0x811c9dc5
    for c in name.lower():
        h = h ^ ord(c)
        h = (h * 0x01000193) & 0xffffffff
    return "%08x" % h


def _user_part(user):
    """A username as a label holds it: one with a dot, which would add a
    label, becomes "0-", up to 24 characters of it with hyphens for the
    dots, a hyphen and its hash."""
    user = str(user).lower()
    if "." not in user:
        return user
    parts = []
    for part in user.replace(".", "-").split("-"):
        if part:
            parts.append(part)
    return "0-" + "-".join(parts)[:24].rstrip("-") + "-" + _name_hash(user)


def host_label(user, name, port):
    """The first label of the host a space's web port is reached at, before
    the wildcard domain: "<user>--<name>--<port>", lowercased.

    A label longer than the 63 characters DNS allows keeps as much of the
    name as fits, then a hyphen and a hash of the whole name, which the
    server routes by. A username with a dot becomes one without, ending in
    a hash of it: john.smith is 0-john-smith-f10b01a9.

    Args:
        user: The username of the space's owner
        name: The space's name, one of its alt names, or a pool's name
        port: The port number, "vnc" for web VNC, or "code" for code-server

    Returns:
        The label, e.g. "alice--web-app--8080"; with the wildcard domain,
        https://alice--web-app--8080.knot.example.com
    """
    user, name, port = _user_part(user), str(name).lower(), str(port).lower()
    full = user + "--" + name + "--" + port
    if len(full) <= _MAX_LABEL:
        return full
    return user + "--" + _short(name, _MAX_LABEL - len(user) - len(port) - 4) + "--" + port


def _short(name, max_len):
    """name in at most max_len characters: as much as fits, then a hyphen
    and the hash of all of it."""
    keep = min(max_len - _HASH_LEN - 1, len(name))
    if keep < 1:
        keep = 1
    return name[:keep].rstrip("-") + "-" + _name_hash(name)


def default_host_label(user, name):
    """The first label of the host a space's default web port is reached
    at, before the wildcard domain: "<user>--<name>", lowercased, shortened
    as host_label does when longer than DNS allows.

    The default web port is the template's http/https port marked default,
    else its first http/https port. For a space whose template declares
    none, it is the agent's first --http-port, or its first --https-port
    when it has no --http-port.

    Args:
        user: The username of the space's owner
        name: The space's name, one of its alt names, or a pool's name

    Returns:
        The label, e.g. "alice--web-app"; with the wildcard domain,
        https://alice--web-app.knot.example.com
    """
    user, name = _user_part(user), str(name).lower()
    full = user + "--" + name
    if len(full) <= _MAX_LABEL:
        return full
    return user + "--" + _short(name, _MAX_LABEL - len(user) - 2)


def user_host_label(name, port=""):
    """The first label of a host under the owner's own subdomain, used when
    the server's user_subdomains setting gives the owner per-user hosts
    (a space's user_subdomains is True): "<name>--<port>", or "<name>" for
    the default web port when port is empty. The owner's username and the
    user_domain of info() follow it.

    Args:
        name: The space's name, one of its alt names, or a pool's name
        port: The port number; empty for the default web port

    Returns:
        The label, e.g. "web-app--8080"; with the username and the user
        domain, https://web-app--8080.alice.knot.example.com
    """
    name = str(name).lower()
    port = str(port).lower() if port else ""
    if not port:
        if len(name) <= _MAX_LABEL:
            return name
        return _short(name, _MAX_LABEL)
    full = name + "--" + port
    if len(full) <= _MAX_LABEL:
        return full
    return _short(name, _MAX_LABEL - len(port) - 2) + "--" + port
