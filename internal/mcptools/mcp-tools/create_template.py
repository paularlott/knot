import knot.template
import scriptling.mcp.tool as tool

name = tool.get_string("name")
image = tool.get_string("image")
description = tool.get_string("description", "")
platform = tool.get_string("platform", "nomad")
hostname = tool.get_string("hostname", "")
memory = tool.get_string("memory", "")
cpus = tool.get_string("cpus", "")
command = tool.get_string_list("command", [])
environment_args = tool.get_string_list("environment", [])
port_args = tool.get_string_list("ports", [])
groups = tool.get_string_list("groups", [])
zones = tool.get_string_list("zones", [])
allow = tool.get_string_list("allow", [])
update_custom_fields = tool.get_string_list("update_custom_fields", [])

# KVM only: the VM's disk size, host devices passed through, and network.
disk = tool.get_string("disk", "")
devices = tool.get_string_list("devices", [])
kvm_network_mode = tool.get_string("kvm_network_mode", "")
kvm_bridge = tool.get_string("kvm_bridge", "")
kvm_network_cidr = tool.get_string("kvm_network_cidr", "")
kvm_ip_range_start = tool.get_string("kvm_ip_range_start", "")
kvm_ip_range_end = tool.get_string("kvm_ip_range_end", "")
kvm_gateway = tool.get_string("kvm_gateway", "")

with_terminal = tool.get_bool("with_terminal", False)
with_ssh = tool.get_bool("with_ssh", False)
with_code_server = tool.get_bool("with_code_server", False)
with_vscode_tunnel = tool.get_bool("with_vscode_tunnel", False)
with_run_command = tool.get_bool("with_run_command", False)
active = tool.get_bool("active", True)
compute_units = tool.get_int("compute_units", 0)
storage_units = tool.get_int("storage_units", 0)
default_port = tool.get_int("default_port", 0)

restricted = tool.get_bool("restricted", False) or len(allow) > 0
ssh_key = tool.get_bool("ssh_key", False)
user_secrets = tool.get_bool("user_secrets", False)
events = tool.get_bool("events", False)

if not name:
    tool.return_error("name is required")

environment = []
for env in environment_args:
    if isinstance(env, dict):
        key = env.get("key", env.get("name"))
        value = env.get("value")
        if key is None or not str(key).strip():
            tool.return_error("environment entries must include a key/name")
        environment.append({"key": str(key).strip(), "value": str(value) if value is not None else ""})
    elif isinstance(env, str):
        if "=" not in env:
            tool.return_error("environment entries must use KEY=value format (e.g. \"NODE_ENV=production\"), {\"key\": ..., \"value\": ...}, or {\"NODE_ENV\": \"production\"}")
        key, value = env.split("=", 1)
        if not key.strip():
            tool.return_error("environment entries must include a key")
        environment.append({"key": key.strip(), "value": value})
    else:
        tool.return_error("environment entries must be strings or dicts")

ports = []
for port in port_args:
    if isinstance(port, dict):
        port_name = str(port.get("name", "")).strip()
        protocol = str(port.get("protocol", "")).strip().lower() or "tcp"
        port_number = port.get("port")
    elif isinstance(port, str):
        protocol = "tcp"
        port_name = ""
        rest = port.strip()
        if "/" in rest:
            rest, protocol = rest.rsplit("/", 1)
            protocol = protocol.strip().lower() or "tcp"
        if ":" in rest:
            port_name, rest = rest.split(":", 1)
            port_name = port_name.strip()
            rest = rest.strip()
        port_number = rest
    else:
        tool.return_error("ports entries must be strings or dicts")

    try:
        port_number = int(port_number)
    except (TypeError, ValueError):
        tool.return_error("ports entries must include a numeric port (got: %r)" % (port,))

    if not (1 <= port_number <= 65535):
        tool.return_error("port number must be between 1 and 65535 (got: %d)" % port_number)
    if protocol not in ("http", "https", "tcp"):
        tool.return_error("port protocol must be http, https, or tcp (got: %s)" % protocol)

    ports.append({"name": port_name, "port": port_number, "protocol": protocol})

if default_port:
    marked = False
    for p in ports:
        if p["port"] == default_port and p["protocol"] in ("http", "https"):
            p["default"] = True
            marked = True
            break
    if not marked:
        tool.return_error("default_port %d is not one of the http/https ports" % default_port)

if platform not in ("nomad", "container", "docker", "podman", "apple", "kvm", "manual"):
    tool.return_error("platform must be nomad, container, docker, podman, apple, kvm or manual (got: %s)" % platform)

# The KVM-only parameters, and the VM's network block.
kvm_network_params = [
    ("kvm_network_mode", kvm_network_mode),
    ("kvm_bridge", kvm_bridge),
    ("kvm_network_cidr", kvm_network_cidr),
    ("kvm_ip_range_start", kvm_ip_range_start),
    ("kvm_ip_range_end", kvm_ip_range_end),
    ("kvm_gateway", kvm_gateway),
]
kvm_network = None
if platform != "kvm":
    for param, value in [("disk", disk), ("devices", devices)] + kvm_network_params:
        if value:
            tool.return_error("%s applies to the kvm platform only" % param)
else:
    if command:
        tool.return_error("the kvm platform has no command: the VM boots its image")
    if restricted:
        # A restricted VM has no network device, so no network block.
        for param, value in kvm_network_params:
            if value:
                tool.return_error("%s cannot be used with restricted: a restricted VM has no network device" % param)
    else:
        mode = kvm_network_mode.strip().lower() or "nat"
        if mode == "nat":
            # NAT: the bridge names the libvirt network; the VM gets its
            # address from it, so no static addressing.
            for param, value in kvm_network_params[2:]:
                if value:
                    tool.return_error("%s is for bridged mode: a nat VM gets its address from the libvirt network" % param)
            kvm_network = {"mode": "nat", "bridge": kvm_bridge.strip() or "default"}
        elif mode == "bridged":
            if not kvm_network_cidr.strip():
                tool.return_error("bridged mode needs kvm_network_cidr, e.g. '192.168.50.0/24'")
            if bool(kvm_ip_range_start.strip()) != bool(kvm_ip_range_end.strip()):
                tool.return_error("kvm_ip_range_start and kvm_ip_range_end go together (or neither, for the whole network)")
            kvm_network = {
                "mode": "bridged",
                "cidr": kvm_network_cidr.strip(),
                "bridge": kvm_bridge.strip(),
                "ip_range_start": kvm_ip_range_start.strip(),
                "ip_range_end": kvm_ip_range_end.strip(),
                "gateway": kvm_gateway.strip(),
            }
        else:
            tool.return_error("kvm_network_mode must be nat or bridged (got: %s)" % kvm_network_mode)

# The restrictions block: everything off unless given.
restrictions = None
if restricted:
    if platform not in ("docker", "podman", "container", "apple", "kvm"):
        tool.return_error("restricted needs the docker, podman, container, apple or kvm platform (got: %s)" % platform)
    if ports:
        tool.return_error("a restricted template cannot expose ports")
    restrictions = {}
    if allow:
        restrictions["network"] = {"allow": list(allow)}
    if ssh_key:
        restrictions["ssh_key"] = True
    if user_secrets:
        restrictions["user_secrets"] = True
    if events:
        restrictions["events"] = True
    if update_custom_fields:
        restrictions["update_custom_fields"] = list(update_custom_fields)

job = ""
volumes = ""
if platform != "manual":
    if not image:
        tool.return_error("image is required unless platform is 'manual'")

    spec = {"image": image}
    if hostname:
        spec["hostname"] = hostname
    if command:
        spec["command"] = list(command)
    if environment:
        spec["environment"] = environment
    if memory:
        spec["memory"] = memory
    if cpus:
        spec["cpus"] = cpus
        spec["cpu_type"] = "cores"
    if disk:
        spec["disk"] = disk
    if devices:
        spec["host_devices"] = list(devices)
    if kvm_network is not None:
        spec["kvm_network"] = kvm_network
    if restrictions is not None:
        spec["restrictions"] = restrictions

    try:
        built = knot.template.build_spec(platform, spec)
    except Exception as e:
        tool.return_error("failed to build template spec: %s" % e)

    job = built.get("job", "")
    volumes = built.get("volumes", "")

template_id = knot.template.create(
    name,
    job=job,
    description=description,
    platform=platform,
    volumes=volumes,
    active=active,
    compute_units=compute_units,
    storage_units=storage_units,
    with_terminal=with_terminal,
    with_vscode_tunnel=with_vscode_tunnel,
    with_code_server=with_code_server,
    with_ssh=with_ssh,
    with_run_command=with_run_command,
    groups=groups,
    zones=zones,
    ports=ports,
)

result = {
    "message": "Template '%s' created successfully" % name,
    "template_id": template_id,
    "platform": platform,
}
if image:
    result["image"] = image
if ports:
    result["ports"] = ports
if kvm_network is not None:
    result["kvm_network"] = kvm_network
if restrictions is not None:
    result["restrictions"] = restrictions

tool.return_object(result)
