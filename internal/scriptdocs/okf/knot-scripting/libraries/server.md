---
type: "API Reference"
title: "knot.server"
description: "Server-wide information (version, wildcard and tunnel domains, space web port hosts), cluster nodes, loaded plugins and a search across everything you may see."
resource: "https://getknot.dev/reference/libraries/server/"
tags:
  - "api"
  - "scripting"
status: stable
generated:
  by: knot/scripts/generate-scripting-docs.mjs
sources:
  - resource: "https://getknot.dev/reference/libraries/server/"
---
# knot.server

The `knot.server` library exposes server-wide information: the server's settings, the cluster's nodes, the loaded plugins, and a search across everything the current user may see.

---

## Functions

| Function | Description |
|----------|-------------|
| `info()` | Get server-wide information |
| `host_label(user, name, port)` | The first label of a space's web port host |
| `default_host_label(user, name)` | The first label of a space's default web port host |
| `user_host_label(name, port="")` | The first label of a space's per-user host |
| `ping()` | Check the server is reachable and the credentials work |
| `cluster_info()` | List the cluster's server nodes |
| `search(query)` | Search everything you may see by name |
| `plugins()` | List the loaded server plugins and what each provides |

---

## Usage

```python
import knot.server as server

info = server.info()
print(info['wildcard_domain'])
```

---

## Info Properties

`info()` returns:
- `version` - The knot server version string.
- `wildcard_domain` - The server's wildcard domain for space web-port URLs (e.g. `*.knot.example.com`); empty when none is configured.
- `user_domain` - The domain of per-user hosts, `<name>.<user>.<user domain>`, in the same form as `wildcard_domain`. It is the wildcard domain unless the server's `user_domain` setting names another; empty when the server serves no per-user hosts.
- `tunnel_domain` - The server's tunnel domain as a dot-prefixed suffix (e.g. `.tunnel.example.com`) that appends straight after a tunnel name; empty when none is configured.

---

## host_label(user, name, port)

The first label of the host a space's web port is reached at, before the wildcard domain: `<user>--<name>--<port>`, lowercased. DNS allows at most 63 characters there, so when the label would be longer, the name is cut short and ends with a hyphen and an 8-character hash of the full name, which knot routes by. A username with a dot becomes one without, ending in a hash of it: `john.smith` is `0-john-smith-f10b01a9`. The web interface and events build the same host.

**Parameters:**
- `user` (string): The username of the space's owner
- `name` (string): The space's name, one of its alt names, or a pool's name
- `port` (int or string): The port number, `"vnc"` for web VNC, or `"code"` for code-server

**Returns:** `string` - The label, such as `alice--web-app--8080`

```python
import knot.server as server

domain = server.info()["wildcard_domain"].lstrip("*")
url = "https://" + server.host_label("alice", "web-app", 8080) + domain
```

---

## default_host_label(user, name)

The first label of the host a space's default web port is reached at, before the wildcard domain: `<user>--<name>`, lowercased and shortened as `host_label` does. The default web port is the template's http or https port marked `default`, or its first http or https port; for a space whose template declares none, the agent's first `--http-port`, or its first `--https-port` when it has no `--http-port`.

**Parameters:**
- `user` (string): The username of the space's owner
- `name` (string): The space's name, one of its alt names, or a pool's name

**Returns:** `string` - The label, such as `alice--web-app`

---

## user_host_label(name, port="")

The first label of a space's host under its owner's own subdomain, for owners the server's `user_subdomains` setting gives per-user hosts (`knot.space.get()` returns `user_subdomains` as `True`): `<name>--<port>`, or `<name>` for the default web port when `port` is empty. The owner's username and `info()`'s `user_domain` follow it. Shortened as `host_label` does when longer than 63 characters.

**Parameters:**
- `name` (string): The space's name, one of its alt names, or a pool's name
- `port` (int or string, optional): The port number; empty for the default web port

**Returns:** `string` - The label, such as `web-app--8080`

```python
import knot.server as server
import knot.space as space

s = space.get("web-app")
info = server.info()
if s["user_subdomains"]:
    url = "https://" + server.user_host_label("web-app") + "." + s["username"].lower() + info["user_domain"].lstrip("*")
else:
    url = "https://" + server.default_host_label(s["username"], "web-app") + info["wildcard_domain"].lstrip("*")
# The server works these out too: s["default_url"] and s["http_urls"]
```

---

## ping()

Check the server is reachable and the credentials work.

**Returns:** `dict` containing `status` (`True`), `version` (the server's knot version) and `zone` (the zone of the server that answered).

---

## cluster_info()

List the servers of the cluster, as the Cluster Info page shows them. Needs the **View Cluster Info** permission.

**Returns:** `list` of dicts sorted by address, each containing:
- `id` (string): Node ID
- `address` (string): Advertised cluster address
- `state` (string): The node's state. In a cluster, e.g. `Alive`, `Suspect` or `Dead`; a server that isn't in a cluster returns `alive`
- `leader` (bool): `True` for its zone's leader. No node of a zone has it while the zone has no leader, nor does a server that isn't in a cluster
- `zone` (string), `hostname` (string)
- `allocated_spaces` (int): Spaces assigned to the node
- `running_spaces` (int): Those of them deployed
- `runtimes` (list): Runtimes the node offers, e.g. `["docker", "kvm"]`, as it gossips them
- `restricted` (list): Runtimes the node can run [restricted spaces](https://getknot.dev/docs/templates/restricted-spaces/) on, e.g. `["docker", "kvm"]` on Linux or `["apple"]` on macOS; empty when it can run none
- `metadata` (dict): All the node's gossip metadata, as strings

---

## search(query)

Search everything the current user may see by name, as the web UI's command palette does. Matching is a case-insensitive substring match on each entity's name, with at most 5 hits per type. Admin entities appear only with the matching manage permission; scripts, skills and commands are your own plus the global ones you may see; MCP servers and tokens are only your own.

**Parameters:**
- `query` (string): Text to look for

**Returns:** `dict` containing `query` and one list per type — `pages`, `spaces`, `templates`, `variables`, `volumes`, `stacks`, `scripts`, `skills`, `commands`, `mcp_servers`, `event_sinks`, `users`, `groups`, `roles` and `tokens` — of dicts with `id`, `name` and, where there is one, `description`. A type with no hits has an empty list.

```python
import knot.server as server

hits = server.search("web")
for s in hits["spaces"]:
    print(s["id"], s["name"])
```

---

## plugins()

List the loaded [server plugins](https://getknot.dev/docs/plugins/) and what each provides. Needs the **Manage Roles** permission. The endpoint exists only while plugins are loaded, so with none the call raises.

**Returns:** `dict` containing:
- `count` (int): Number of loaded plugins
- `plugins` (list): Dicts with `name`, `version`, `description`, `permissions` (`{id, label}`), `menus`, `pages`, `peers`, `mcp_tools` (`{name, description, handler, permission, parameters}`), `handlers` (`{handler, permission}`), `field_handlers` (`{id, label, permission}`) and `libs` (`{name, version}`)
- `failed` (list): Plugins that did not load, each `{name, path, reason}`
- `warnings` (list): Load warnings
