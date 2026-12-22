# knot.template - Template management library for Knot server

import json

import knot.apiclient as api
import urllib.parse


def _enc(s):
    """URL-encode a path segment for safe interpolation into a URL."""
    return urllib.parse.quote(str(s), safe='')

def _custom_fields(fields):
    """Normalize custom field declarations for the API.

    Each entry is a dict: name (required), description, type ("text"
    default, "masked", "number", "bool", "autocomplete" or "textarea"),
    handler (plugin field handler id, autocomplete only), language (editor
    language, textarea only) and default. A boolean default becomes the
    string "true"/"false"; other scalars are stringified — values are
    stored as strings regardless of type.
    """
    if fields is None:
        return []
    out = []
    for cf in fields:
        default = cf.get("default", "")
        if default is True:
            default = "true"
        elif default is False:
            default = "false"
        elif default is None:
            default = ""
        elif not isinstance(default, str):
            default = str(default)
        options = cf.get("options", [])
        if options is None:
            options = []
        options = [str(o) for o in options]
        out.append({
            "name": str(cf.get("name", "")),
            "description": str(cf.get("description", "")),
            "type": cf.get("type", "text") or "text",
            "handler": str(cf.get("handler", "") or ""),
            "language": str(cf.get("language", "") or ""),
            "default": default,
            "required": bool(cf.get("required", False)),
            "options": options,
            "show_on_create": bool(cf.get("show_on_create", False)),
        })
    return out


def field_options(handler_id, query=""):
    """Resolve a plugin field handler's option keys as the requesting user.

    Returns the valid values for a handler-backed custom field — the same
    list the space form's dropdown offers and the API's validation accepts —
    or None when the handler cannot be reached. Entries may be plain strings
    or key/text pairs; keys are returned (text stands in when a pair carries
    no key). query is passed to the handler as the text typed so far, for
    handlers that filter (autocomplete fields).
    """
    path = f"/api/plugins/field-handlers/{_enc(handler_id)}"
    if query:
        path += "?query=" + _enc(query)
    try:
        response = api.get(path)
    except Exception:
        return None
    if not response:
        return None
    # Careful with type names here: this module defines a function named
    # list, which shadows the list builtin — isinstance(x, list) passes the
    # function and fails. Dict is safe, so branch on that and treat
    # everything else as the bare option array.
    if isinstance(response, dict):
        options = response.get("options")
    else:
        options = response
    if options is None:
        return None
    keys = []
    try:
        for option in options:
            if isinstance(option, dict):
                keys.append(str(option.get("key", option.get("text", ""))))
            else:
                keys.append(str(option))
    except Exception:
        return None
    return keys


def _custom_field_defs(fields, resolve_options=False):
    """Parse template custom field definitions.

    Each entry carries name, description, type, required, default, language
    (textarea only, when set) and its option source: options (a manual list)
    or handler (a plugin field handler id). With resolve_options,
    handler-backed fields get their options resolved via field_options — the
    same dispatch the space form and the API's validation use, so the
    discovered values are exactly the values the API accepts. A handler that
    cannot be reached is skipped; its options stay unset.
    """
    out = []
    for cf in fields or []:
        entry = {
            "name": cf.get("name", ""),
            "description": cf.get("description", ""),
            "type": cf.get("type") or "text",
            "required": bool(cf.get("required", False)),
        }
        if cf.get("language"):
            entry["language"] = cf.get("language")
        if cf.get("show_on_create"):
            entry["show_on_create"] = True
        default = cf.get("default", "")
        if default != "":
            entry["default"] = default
        options = cf.get("options") or []
        handler = cf.get("handler", "")
        if options:
            # Never call the list() builtin here: this module defines a
            # function named list (the public API), which shadows it inside
            # the module — list(options) would recurse through list() back
            # into this helper.
            entry["options"] = options
        elif handler:
            entry["handler"] = handler
            if resolve_options:
                keys = field_options(handler)
                if keys is not None:
                    entry["options"] = keys
        out.append(entry)
    return out


def list(include_inactive=False, resolve_options=False):
    """List all templates visible to the current user.

    Custom fields carry their full definitions (type, required, default,
    options or handler). With resolve_options=True, handler-backed fields
    have their options resolved as the requesting user — one plugin call
    per field — so callers (e.g. MCP discovery tools) see exactly the
    values the API accepts.

    Args:
        include_inactive: If True, include inactive templates. Default False
            (only active templates are returned).
        resolve_options: Resolve handler-backed option lists live. Default
            False (such fields name their handler instead).
    """
    response = api.get("/api/templates")

    result = []
    for tmpl in response.get("templates") or []:
        if not include_inactive and not tmpl.get("active", False):
            continue

        result.append({
            "id": tmpl.get("template_id"),
            "name": tmpl.get("name"),
            "description": tmpl.get("description", ""),
            "platform": tmpl.get("platform", ""),
            "active": tmpl.get("active", False),
            "usage": tmpl.get("usage", 0),
            "deployed": tmpl.get("deployed", 0),
            # Whether any node in the zone currently offers the runtime this
            # template needs (always true for manual and Nomad templates).
            "runtime_available": tmpl.get("runtime_available", True),
            "custom_fields": _custom_field_defs(tmpl.get("custom_fields"), resolve_options),
        })

    return result


def get(template_id, resolve_options=False):
    """Get template by ID or name.

    Custom fields carry their full definitions (type, required, default,
    options). With resolve_options=True, handler-backed fields have their
    options resolved as the requesting user — one handler call per field —
    so callers (e.g. MCP tools) see exactly the values the API accepts.
    """
    response = api.get(f"/api/templates/{_enc(template_id)}")
    return _parse_template(response, resolve_options)


def validate(platform, job="", volumes=""):
    """Validate template job and volume specifications without saving.

    platform is "nomad", "container", "docker", "podman", "apple", "kvm" or
    "manual". Returns valid (True when there are no errors) and errors, a
    list of {field, line, message} dicts, absent when valid.
    """
    return api.post("/api/templates/validate", {
        "platform": platform,
        "job": job,
        "volumes": volumes,
    })


def build_spec(platform, spec, original_job="", original_volumes=""):
    """Build native job and volume text from a unified spec.

    Converts a runtime-agnostic spec (image, environment, ports, storage,
    memory, cpus, etc.) into the platform's native job definition (Nomad HCL,
    container YAML or KVM VM YAML) and volume definition text. This is the
    same conversion the UI spec wizard applies on "Apply".

    When original_job / original_volumes are provided, the server patches the
    unified spec into them field-by-field, preserving any hand-written
    content outside the wizard's surface. Pass empty strings to build from
    scratch.

    Args:
        platform: Target platform ("nomad", "container", "docker", "podman",
            "apple" or "kvm").
        spec: Unified spec dict. Recognised keys include image, hostname,
            name, command (list), environment (list of {key, value}), ports
            (list of {host_port, container_port, protocol, label}), storage
            (list of StorageEntry dicts), devices, memory, cpus, cpu_type,
            cap_add, cap_drop, network, privileged, auth, templates, and
            restrictions ({network: {allow}, ssh_key, user_secrets, events,
            update_custom_fields}, any key optional; {} for a restricted
            space with everything off, None or absent for an ordinary one).
            For kvm: image (a cloud image name, URL or node path), hostname,
            name, environment, memory, cpus, disk (the VM disk's virtual
            size, e.g. "20G"), host_devices (list of PCI, USB or
            vendor:product device ids) and kvm_network ({mode: "nat" or
            "bridged", bridge, cidr, ip_range_start, ip_range_end, gateway};
            nat takes only bridge, the libvirt network). An ordinary kvm
            template needs kvm_network; a restricted one has none.
        original_job: Existing native job text to patch (default "").
        original_volumes: Existing native volume text to patch (default "").

    Returns:
        A dict containing:
        - job: Native job definition text (Nomad HCL, or YAML).
        - volumes: Volume definition text (YAML).

    Raises:
        Exception if not configured or on API error.
    """
    response = api.post("/api/spec/build", {
        "platform": platform,
        "original_job": original_job,
        "original_volumes": original_volumes,
        "spec": spec,
    })
    return {
        "job": response.get("job", "") if response else "",
        "volumes": response.get("volumes", "") if response else "",
    }


def nodes(template_id):
    """List available nodes for a local-container or KVM template."""
    response = api.get(f"/api/templates/{_enc(template_id)}/nodes")
    return [{
        "node_id": n.get("node_id", ""),
        "hostname": n.get("hostname", ""),
        "running_spaces": n.get("running_spaces", 0),
        "total_spaces": n.get("total_spaces", 0),
    } for n in response or []]


def _default_schedule():
    """The schedule a template without one has, as the API returns it: seven
    days, Sunday first, none of them enabled."""
    return [{"enabled": False, "from": "12:00am", "to": "11:59pm"} for _ in range(7)]


def create(name, job="", description="", platform="", volumes="", active=True,
           compute_units=0, storage_units=0, with_terminal=False,
           with_vscode_tunnel=False, with_code_server=False, with_ssh=False,
           with_run_command=False, allow_node_migration=False,
           schedule_enabled=False, icon_url="", with_vnc=False,
           groups=None, zones=None, paths=None, disable_user_activity=False,
           disable_file_storage=False, disable_user_secrets=False,
           health_check_type="none", health_check_config="", health_check_skip_ssl_verify=False,
           health_check_timeout=10, health_check_interval=30, health_check_max_failures=3,
           health_check_auto_restart=False, ports=None, jobs=None,
           max_uptime=0, max_uptime_unit="disabled",
           idle_timeout=0, idle_timeout_unit="disabled",
           port_forwards=None,
           custom_fields=None, schedule=None):
    """Create a new template.

    platform is "nomad", "container", "docker", "podman", "apple", "kvm" or
    "manual" (no job: a template knot does not run itself).

    ports is a list of dicts: name, port and protocol — one of "http",
    "https", "tcp" or "shared". http/https ports get dev URLs, tcp ports
    are published on the host, and a shared port is reachable by every
    user in the same zone through a port forward (as user--space), not
    just the space's owner.
    An http/https port may carry "default": True to be the port a space's
    host without a port (user--space) opens; at most one may, and with
    none marked the first http/https port is the default.

    port_forwards is a list of {"local_port", "space", "remote_port"} dicts
    seeded into every space created from the template; the space connects
    to each target automatically when it starts. space is a target
    reference: a space or pool name you own, or user--name for another
    user's shared port.

    custom_fields is a list of dicts declaring the template's custom
    fields: name, description, type ("text", "masked", "number", "bool",
    "select", "autocomplete" or "textarea"), handler (a plugin field handler
    id) or options (a manual list), of which select and autocomplete take
    exactly one, language (the editor language, textarea only), default (a
    bool default becomes "true"/"false"), required (bool) and show_on_create
    (bool: an optional field shown on the create-space form without opening
    its optional fields toggle).
    The list order is the order the form shows the fields in.

    schedule is the times spaces may run while schedule_enabled is True: a
    list of exactly seven dicts, Sunday first, each with enabled (bool), from
    and to (times such as "9:00am"). A space can't run on a day that isn't
    enabled, and by default none is, so pass one with schedule_enabled=True.
    """
    volumes = _with_paths(volumes, paths)
    body = {
        "name": name,
        "job": job,
        "description": description,
        "platform": platform,
        "volumes": volumes,
        "active": active,
        "compute_units": compute_units,
        "storage_units": storage_units,
        "with_terminal": with_terminal,
        "with_vscode_tunnel": with_vscode_tunnel,
        "with_code_server": with_code_server,
        "with_ssh": with_ssh,
        "with_run_command": with_run_command,
        "with_vnc": with_vnc,
        "allow_node_migration": allow_node_migration,
        "schedule_enabled": schedule_enabled,
        "icon_url": icon_url,
        "groups": groups or [],
        "zones": zones or [],
        "schedule": schedule if schedule is not None else _default_schedule(),
        "custom_fields": _custom_fields(custom_fields),
        "disable_user_activity": disable_user_activity,
        "disable_file_storage": disable_file_storage,
        "disable_user_secrets": disable_user_secrets,
        "health_check_type": health_check_type,
        "health_check_config": "" if health_check_type in ("none", "agent") else health_check_config,
        "health_check_skip_ssl_verify": health_check_skip_ssl_verify,
        "health_check_timeout": health_check_timeout,
        "health_check_interval": health_check_interval,
        "health_check_max_failures": health_check_max_failures,
        "health_check_auto_restart": health_check_auto_restart,
        "ports": ports or [],
        "jobs": jobs or [],
        "max_uptime": max_uptime,
        "max_uptime_unit": max_uptime_unit,
        "idle_timeout": idle_timeout,
        "idle_timeout_unit": idle_timeout_unit,
        "port_forwards": port_forwards or [],
    }

    response = api.post("/api/templates", body)
    return response.get("template_id")


def update(template_id, name=None, job=None, description=None, platform=None,
           volumes=None, active=None, compute_units=None, storage_units=None,
           with_terminal=None, with_vscode_tunnel=None, with_code_server=None,
           with_ssh=None, with_run_command=None, allow_node_migration=None,
           schedule_enabled=None, with_vnc=None,
           icon_url=None, groups=None, zones=None, paths=None, disable_user_activity=None,
           disable_file_storage=None, disable_user_secrets=None,
           health_check_type=None, health_check_config=None, health_check_skip_ssl_verify=None,
           health_check_timeout=None, health_check_interval=None, health_check_max_failures=None,
           health_check_auto_restart=None, ports=None, jobs=None,
           max_uptime=None, max_uptime_unit=None,
           idle_timeout=None, idle_timeout_unit=None,
           port_forwards=None,
           custom_fields=None, schedule=None):
    """Update template properties.

    custom_fields, when given, replaces the template's custom fields (same
    shape as create); omitted leaves them unchanged. schedule, when given,
    replaces all seven days in the same way.
    """
    current = api.get(f"/api/templates/{_enc(template_id)}")
    volumes_value = volumes if volumes is not None else current.get("volumes", "")
    volumes_value = _with_paths(volumes_value, paths)

    body = {
        "name": name if name is not None else current.get("name"),
        "job": job if job is not None else current.get("job", ""),
        "description": description if description is not None else current.get("description", ""),
        "platform": platform if platform is not None else current.get("platform", ""),
        "volumes": volumes_value,
        "active": active if active is not None else current.get("active", True),
        "compute_units": compute_units if compute_units is not None else current.get("compute_units", 0),
        "storage_units": storage_units if storage_units is not None else current.get("storage_units", 0),
        "with_terminal": with_terminal if with_terminal is not None else current.get("with_terminal", False),
        "with_vscode_tunnel": with_vscode_tunnel if with_vscode_tunnel is not None else current.get("with_vscode_tunnel", False),
        "with_code_server": with_code_server if with_code_server is not None else current.get("with_code_server", False),
        "with_ssh": with_ssh if with_ssh is not None else current.get("with_ssh", False),
        "with_run_command": with_run_command if with_run_command is not None else current.get("with_run_command", False),
        "with_vnc": with_vnc if with_vnc is not None else current.get("with_vnc", False),
        "allow_node_migration": allow_node_migration if allow_node_migration is not None else current.get("allow_node_migration", False),
        "schedule_enabled": schedule_enabled if schedule_enabled is not None else current.get("schedule_enabled", False),
        "icon_url": icon_url if icon_url is not None else current.get("icon_url", ""),
        "groups": groups if groups is not None else current.get("groups") or [],
        "zones": zones if zones is not None else current.get("zones") or [],
        "schedule": schedule if schedule is not None else current.get("schedule") or [],
        "custom_fields": _custom_fields(custom_fields) if custom_fields is not None else current.get("custom_fields") or [],
        "startup_script_id": current.get("startup_script_id", ""),
        "shutdown_script_id": current.get("shutdown_script_id", ""),
        "auto_start": current.get("auto_start", False),
        "max_uptime": max_uptime if max_uptime is not None else current.get("max_uptime", 0),
        "max_uptime_unit": max_uptime_unit if max_uptime_unit is not None else current.get("max_uptime_unit", "disabled"),
        "idle_timeout": idle_timeout if idle_timeout is not None else current.get("idle_timeout", 0),
        "idle_timeout_unit": idle_timeout_unit if idle_timeout_unit is not None else current.get("idle_timeout_unit", "disabled"),
        "disable_user_activity": disable_user_activity if disable_user_activity is not None else current.get("disable_user_activity", False),
        "disable_file_storage": disable_file_storage if disable_file_storage is not None else current.get("disable_file_storage", False),
        "disable_user_secrets": disable_user_secrets if disable_user_secrets is not None else current.get("disable_user_secrets", False),
        "health_check_type": health_check_type if health_check_type is not None else current.get("health_check_type", "none"),
        "health_check_config": health_check_config if health_check_config is not None else current.get("health_check_config", ""),
        "health_check_skip_ssl_verify": health_check_skip_ssl_verify if health_check_skip_ssl_verify is not None else current.get("health_check_skip_ssl_verify", False),
        "health_check_timeout": health_check_timeout if health_check_timeout is not None else current.get("health_check_timeout", 10),
        "health_check_interval": health_check_interval if health_check_interval is not None else current.get("health_check_interval", 30),
        "health_check_max_failures": health_check_max_failures if health_check_max_failures is not None else current.get("health_check_max_failures", 3),
        "health_check_auto_restart": health_check_auto_restart if health_check_auto_restart is not None else current.get("health_check_auto_restart", False),
        "ports": ports if ports is not None else current.get("ports") or [],
        "jobs": jobs if jobs is not None else current.get("jobs") or [],
        "port_forwards": port_forwards if port_forwards is not None else current.get("port_forwards") or [],
    }
    if body["health_check_type"] in ("none", "agent"):
        body["health_check_config"] = ""

    api.put(f"/api/templates/{_enc(template_id)}", body)
    return True


def delete(template_id):
    """Delete a template."""
    api.delete(f"/api/templates/{_enc(template_id)}")
    return True


def get_icons():
    """Get list of available icons."""
    response = api.get("/api/icons")

    result = []
    for icon in response or []:
        result.append({
            "description": icon.get("description", ""),
            "source": icon.get("source", ""),
            "url": icon.get("url", "")
        })

    return result


def field_handlers():
    """List the field handlers loaded plugins declare, for binding to a
    custom field's handler. Needs the manage templates permission; raises
    when no plugins are loaded.

    Returns:
        A list of dicts, each containing:
        - id: Qualified handler ID to use as a custom field's handler,
          e.g. "plugin.jira.projects"
        - label: Human-readable label
        - plugin: The plugin providing the handler

    Raises:
        Exception if no plugins are loaded, you lack the permission, or on API error
    """
    response = api.get("/api/plugins/field-handlers")
    return [{
        "id": h.get("id", ""),
        "label": h.get("label", ""),
        "plugin": h.get("plugin", ""),
    } for h in response.get("handlers") or []]


def export(template_id):
    """Export a template as portable YAML, with script IDs replaced by script
    names. Needs the manage templates permission.

    Args:
        template_id: Template name or ID

    Returns:
        The YAML text, ready for import_yaml() on this or another server

    Raises:
        Exception if the template is not found, you lack the permission, or on API error
    """
    return api.get(f"/api/templates/{_enc(template_id)}/export")


def import_yaml(yaml_text):
    """Create or update a template from YAML as export() writes it.

    A template with the YAML's name is updated in place; otherwise a new
    one is created. Startup and shutdown scripts are looked up by name and
    dropped when no such script exists. Needs the manage templates permission.

    Args:
        yaml_text: The template YAML

    Returns:
        The ID of the created or updated template

    Raises:
        Exception if the YAML is invalid or has no name, you lack the
        permission, or on API error
    """
    response = api.post("/api/templates/import", yaml_text)
    return response.get("template_id") if response else None


def parse_spec(platform, job, volumes=""):
    """Convert a template's native job and volume text into the unified spec
    build_spec() takes, as the UI spec wizard does when it opens. Needs the
    manage templates permission.

    Args:
        platform: "nomad", "container", "docker", "podman", "apple" or "kvm"
        job: Native job text (Nomad HCL, container YAML or KVM VM YAML)
        volumes: Volume definition YAML (default "")

    Returns:
        A dict containing:
        - wizardable: Whether the spec could be converted
        - reason: Why not, when wizardable is False
        - spec: The unified spec dict (image, environment, ports, storage,
          memory, cpus, ...), or None
        - fully_representable: Whether the unified spec holds everything in
          the native text; when False, build_spec() with the original text
          keeps what it cannot represent
        - advanced_reason: What the unified spec cannot represent

    Raises:
        Exception if you lack the permission, or on API error
    """
    response = api.post("/api/spec/parse", {
        "platform": platform,
        "job": job,
        "volumes": volumes,
    })
    return {
        "wizardable": response.get("wizardable", False),
        "reason": response.get("reason", ""),
        "spec": response.get("spec"),
        "fully_representable": response.get("fully_representable", False),
        "advanced_reason": response.get("advanced_reason", ""),
    }


def base_images():
    """Get the catalog of base images the spec wizard offers.

    Returns:
        A dict containing:
        - version: Manifest schema version
        - manifest_version: Catalog revision (yyyymmddbb)
        - description: Catalog description
        - registry_auth: Whether the server has base image registry
          credentials configured
        - images: List of dicts with name, display_name, description, image
          (may contain ${{ .server.base_image_registry }}), icon, category,
          tags, default_memory, default_cpus, default_cores, recommended and
          optional default_env, default_port and volumes

    Raises:
        Exception if not configured or on API error
    """
    response = api.get("/api/base-images")
    return {
        "version": response.get("version", 0),
        "manifest_version": response.get("manifest_version", ""),
        "description": response.get("description", ""),
        "registry_auth": response.get("registry_auth", False),
        "images": response.get("images") or [],
    }


def refresh_base_images():
    """Fetch the base image catalog from its update URL now. Needs the manage
    templates permission, and base image updates enabled with an update URL
    in the server configuration.

    Returns:
        A dict containing:
        - updated: Whether a newer catalog was stored
        - active_version: The catalog revision now in use
        - update_url: The URL fetched

    Raises:
        Exception if updates are not configured (HTTP 409), the fetch fails
        (HTTP 502), you lack the permission, or on API error
    """
    response = api.post("/api/base-images/refresh")
    return {
        "updated": response.get("updated", False),
        "active_version": response.get("active_version", ""),
        "update_url": response.get("update_url", ""),
    }


def capabilities():
    """List the Linux capabilities the spec wizard offers for cap_add and
    cap_drop.

    Returns:
        A list of dicts, each containing name (e.g. "CAP_NET_ADMIN"),
        description and common (True for the commonly used ones)

    Raises:
        Exception if not configured or on API error
    """
    response = api.get("/api/capabilities")
    return [{
        "name": c.get("name", ""),
        "description": c.get("description", ""),
        "common": c.get("common", False),
    } for c in response.get("capabilities") or []]


def _strip_paths_block(yaml_str):
    """Remove a top-level 'paths:' block from a YAML string."""
    lines = yaml_str.splitlines(keepends=True)
    out = []
    in_paths = False
    for line in lines:
        if in_paths:
            if line.startswith(' ') or line.startswith('\t') or not line.strip():
                continue
            in_paths = False
        if line.rstrip('\r\n') == 'paths:':
            in_paths = True
        else:
            out.append(line)
    return ''.join(out)


def _with_paths(volumes, paths):
    """Append managed path definitions to a template volume specification."""
    if paths is None:
        return volumes

    if isinstance(paths, str):
        paths = [paths]

    paths = [path for path in paths if path]
    if not paths:
        return volumes

    result = _strip_paths_block(volumes or "").rstrip()
    if result:
        result += "\n"

    result += "paths:\n"
    for path in paths:
        result += f"  - {json.dumps(path)}\n"

    return result


def _parse_template(response, resolve_options=False):
    """Parse a template response into a standardized dict."""
    schedule = []
    for day in response.get("schedule") or []:
        schedule.append({
            "enabled": day.get("enabled", False),
            "from": day.get("from", ""),
            "to": day.get("to", "")
        })

    custom_fields = _custom_field_defs(response.get("custom_fields"), resolve_options)

    return {
        "id": response.get("template_id"),
        "name": response.get("name"),
        "description": response.get("description", ""),
        "platform": response.get("platform", ""),
        "job": response.get("job", ""),
        "volumes": response.get("volumes", ""),
        "active": response.get("active", False),
        "is_managed": response.get("is_managed", False),
        "compute_units": response.get("compute_units", 0),
        "storage_units": response.get("storage_units", 0),
        "usage": response.get("usage", 0),
        "deployed": response.get("deployed", 0),
        "hash": response.get("hash", ""),
        "with_terminal": response.get("with_terminal", False),
        "with_vscode_tunnel": response.get("with_vscode_tunnel", False),
        "with_code_server": response.get("with_code_server", False),
        "with_ssh": response.get("with_ssh", False),
        "with_run_command": response.get("with_run_command", False),
        "with_vnc": response.get("with_vnc", False),
        "allow_node_migration": response.get("allow_node_migration", False),
        "kvm_network_mode": response.get("kvm_network_mode", ""),
        "kvm_network_cidr": response.get("kvm_network_cidr", ""),
        "kvm_ip_range_start": response.get("kvm_ip_range_start", ""),
        "kvm_ip_range_end": response.get("kvm_ip_range_end", ""),
        "kvm_gateway": response.get("kvm_gateway", ""),
        "kvm_bridge": response.get("kvm_bridge", ""),
        # Whether any node in the zone currently offers the runtime this
        # template needs (always true for manual and Nomad templates).
        "runtime_available": response.get("runtime_available", True),
        # Whether the template's spaces are restricted (its spec has a
        # restrictions block). The API says so only here, not in the list.
        "restricted": response.get("restricted", False),
        "schedule_enabled": response.get("schedule_enabled", False),
        "auto_start": response.get("auto_start", False),
        "max_uptime": response.get("max_uptime", 0),
        "max_uptime_unit": response.get("max_uptime_unit", "disabled"),
        "idle_timeout": response.get("idle_timeout", 0),
        "idle_timeout_unit": response.get("idle_timeout_unit", "disabled"),
        "icon_url": response.get("icon_url", ""),
        "groups": response.get("groups") or [],
        "zones": response.get("zones") or [],
        "schedule": schedule,
        "custom_fields": custom_fields,
        "disable_user_activity": response.get("disable_user_activity", False),
        "disable_file_storage": response.get("disable_file_storage", False),
        "disable_user_secrets": response.get("disable_user_secrets", False),
        "health_check_type": response.get("health_check_type", "none"),
        "health_check_config": response.get("health_check_config", ""),
        "health_check_skip_ssl_verify": response.get("health_check_skip_ssl_verify", False),
        "health_check_timeout": response.get("health_check_timeout", 10),
        "health_check_interval": response.get("health_check_interval", 30),
        "health_check_max_failures": response.get("health_check_max_failures", 3),
        "health_check_auto_restart": response.get("health_check_auto_restart", False),
        "ports": response.get("ports") or [],
    }
