import knot.server
import knot.space
import knot.template
import scriptling.mcp.tool as tool

space_name = tool.get_string("name")
try:
    space = knot.space.get(space_name)
except Exception:
    tool.return_error(f"Space '{space_name}' not found")

urls = []
try:
    server_info = knot.server.info()
    wildcard_domain = server_info.get("wildcard_domain", "")
    if wildcard_domain:
        username = space.get("username", "")
        name = space.get("name", "") or space_name
        per_user = space.get("user_subdomains", False)
        # Per-user hosts may be under a domain of their own.
        domain = server_info.get("user_domain", "") if per_user else wildcard_domain
        if domain.startswith("*"):
            domain = domain[1:]
        elif not domain.startswith("."):
            domain = "." + domain
        template_name = space.get("template_name", "") or space.get("template_id", "")

        def host(port):
            # The per-user form when the server gives the owner one, else
            # the flat form; an empty port is the default web port.
            if per_user:
                return knot.server.user_host_label(name, port) + "." + username.lower()
            if port:
                return knot.server.host_label(username, name, port)
            return knot.server.default_host_label(username, name)

        if username and template_name:
            template = knot.template.get(template_name)
            web_ports = []
            for port in template.get("ports") or []:
                if port.get("protocol", "") in ("http", "https") and int(port.get("port", 0)):
                    web_ports.append(port)
            default_port = None
            for port in web_ports:
                if port.get("default", False):
                    default_port = port
            if default_port is None and web_ports:
                default_port = web_ports[0]
            # The default web port's host, without a port, comes first.
            if default_port is not None:
                urls.append({
                    "name": default_port.get("name", ""),
                    "port": int(default_port.get("port", 0)),
                    "protocol": default_port.get("protocol", ""),
                    "default": True,
                    "url": "https://" + host("") + domain,
                })
            for port in web_ports:
                urls.append({
                    "name": port.get("name", ""),
                    "port": int(port.get("port", 0)),
                    "protocol": port.get("protocol", ""),
                    "url": "https://" + host(int(port.get("port", 0))) + domain,
                })
except Exception:
    pass

try:
    if not urls and space.get("default_url", ""):
        # No web ports in the template, or it can't be read: the agent's own
        # ports.
        urls.append({
            "name": "",
            "port": int(space.get("default_http_port", "0") or 0),
            "protocol": "http",
            "default": True,
            "url": space.get("default_url", ""),
        })
        http_ports = space.get("http_ports") or {}
        for port, url in (space.get("http_urls") or {}).items():
            urls.append({"name": http_ports.get(port, ""), "port": int(port), "protocol": "http", "url": url})
except Exception:
    pass

if urls:
    space["urls"] = urls

tool.return_object(space)
