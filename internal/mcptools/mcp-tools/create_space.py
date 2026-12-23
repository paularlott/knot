import knot.server
import knot.space
import knot.template
import scriptling.mcp.tool as tool

name = tool.get_string("name")
template_name = tool.get_string("template_name")
description = tool.get_string("description", "")
shell = tool.get_string("shell", "bash")
custom_field_args = tool.get_string_list("custom_fields", [])
start_on_create = tool.get_bool("start_on_create", False)

custom_fields = []
for custom_field in custom_field_args:
    if isinstance(custom_field, dict):
        if "name" in custom_field:
            field_name = custom_field.get("name")
            field_value = custom_field.get("value")
            if not field_name or not isinstance(field_name, str) or not field_name.strip():
                tool.return_error("custom_fields entries must include a field name")
            custom_fields.append({"name": field_name.strip(), "value": str(field_value) if field_value is not None else ""})
        else:
            for k, v in custom_field.items():
                if not isinstance(k, str) or not k.strip():
                    tool.return_error("custom_fields keys must be non-empty strings")
                custom_fields.append({"name": k.strip(), "value": str(v) if v is not None else ""})
    elif isinstance(custom_field, str):
        if "=" not in custom_field:
            tool.return_error("custom_fields entries must use name=value format (e.g. \"ExcludeDebug=123\"), {\"name\": ..., \"value\": ...}, or {\"ExcludeDebug\": \"123\"}")
        field_name, field_value = custom_field.split("=", 1)
        if not field_name.strip():
            tool.return_error("custom_fields entries must include a field name")
        custom_fields.append({"name": field_name.strip(), "value": field_value})
    else:
        tool.return_error("custom_fields entries must be strings or dicts")

space_id = knot.space.create(
    name,
    template_name,
    description=description,
    shell=shell,
    custom_fields=custom_fields,
    start_on_create=start_on_create,
)

message = f"Space '{name}' created successfully with ID: {space_id}"
if start_on_create:
    message += " and started"

urls = []
try:
    server_info = knot.server.info()
    wildcard_domain = server_info.get("wildcard_domain", "")
    if wildcard_domain:
        template = knot.template.get(template_name)
        space = knot.space.get(name)
        username = space.get("username", "")
        per_user = space.get("user_subdomains", False)
        # Per-user hosts may be under a domain of their own.
        domain = server_info.get("user_domain", "") if per_user else wildcard_domain
        if domain.startswith("*"):
            domain = domain[1:]
        elif not domain.startswith("."):
            domain = "." + domain

        def host(port):
            # The per-user form when the server gives the owner one, else
            # the flat form; an empty port is the default web port.
            if per_user:
                return knot.server.user_host_label(name, port) + "." + username.lower()
            if port:
                return knot.server.host_label(username, name, port)
            return knot.server.default_host_label(username, name)

        if username:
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

result = {"message": message}
if urls:
    result["urls"] = urls

tool.return_object(result)
