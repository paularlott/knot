# Restricted spaces

A restricted space is a place for AI agents and automation to work with no
network beyond what its template allows, and no use of knot from inside it
beyond a short list. Its user works with it from outside exactly as with any
other space.

It is not a containment system for hostile code. Docker and podman spaces
share the host kernel; KVM and Apple container spaces run in their own VM,
which is a stronger boundary but still not a promise. Anything the space is
given (files, granted buckets, the SSH key or personal secrets when the
template lets them in) can be sent to any destination it is allowed to reach;
knot does not inspect traffic.

Target runtimes: docker, podman and KVM on Linux, Apple containers on macOS.
Nomad is not supported: a Nomad spec with a `restrictions` key is refused.

## The template block

A template turns restriction on with a top-level `restrictions` key in its
container or KVM spec:

```yaml
restrictions:
  network:
    allow:
      - github.com:443
      - api.openai.com:443
  user_secrets: false
  ssh_key: false
  events: false
  update_custom_fields:
    - status
    - branch
```

`restrictions: {}` is a restricted space with everything off.

| Key | Meaning | Default |
|---|---|---|
| `network.allow` | `host:port` entries reachable through the egress proxy | none: only the knot server |
| `user_secrets` | the space may read its owner's personal secrets (Knot Pro) | `false` |
| `ssh_key` | the owner's SSH private key is delivered into the space | `false` |
| `events` | the space may raise custom events (`knot event`, `knot.event`) | `false` |
| `update_custom_fields` | custom fields the space itself may read and update (`knot agent get-field` / `set-field`) | none |

- The key present = restricted. There is no restricted-with-network mode,
  and none of these keys does anything without the block: a template without
  it gives ordinary spaces, exactly as before.
- The key must be written at the start of its own line in the template
  (`restrictions:`). Template variables, custom fields and conditions may be
  used inside the block and anywhere else in the spec; which fields are
  listed in `update_custom_fields`, and what those fields feed, is the
  template author's choice. A field change takes effect as custom fields
  always do for the rest of the spec (at the next start), and at once for
  the block itself, whose options are re-derived on each decision: a listed
  field the block uses (say an `allow` entry) lets the space change that
  option itself.
- Unknown keys, a non-list `allow`, a malformed entry or a non-boolean
  `user_secrets`/`ssh_key`/`events` are validation errors in the editor, and refuse
  the start of a space.
- `allow` entries: `host:port`, `*.domain:port` or an IP literal with a
  port. Names are matched as the client asked for them, never against an
  address the space supplied unless the entry is that address.
- The template function `secret` used while a spec is resolved (at create
  and start, on the server) is unaffected: what a template puts into the
  space is its author's choice. The restriction is on what the running space
  can read.
- Whether a template is restricted is fixed when it is created. Every save
  of an existing template (update, import over it, restore) refuses to add
  or remove the block (`specvalidate.RestrictedChanged`, read with
  `egress.SpecRestricted` as validation reads it), while the block's
  contents may change. A space's or pool's template is fixed when it is
  created too: an update with another `template_id` is refused
  (`service.SpaceTemplateFixedMessage`, `service.PoolTemplateFixedMessage`,
  400), and restore skips a space record whose template differs from the
  live space's. To change, create a new template and new spaces, so no space
  is ever converted by either route: nothing an ordinary space holds (an
  installed SSH key, persistent forwards, a VM's network setup) reaches a
  restricted one, and no restricted guest's setup is left in an ordinary
  one. A deleted
  template has no spaces left, so an import or restore over one creates it
  afresh, either way.

## How restricted status is decided and carried

There is no stored flag and no schema change. Status is re-derived on demand
in one place (`service.SpaceRestrictions`):

1. **Is it restricted?** The space's template text has a top-level
   `restrictions:` line (`egress.TemplateRestricted`). This plain check is
   also what placement and the create form use, so a space that was never
   started is judged the same way.
2. **Its options** come from the block in the space's resolved spec (the
   template with the space's variables and custom fields), parsed by
   `egress.ParseRestrictions`. A block that is missing from the resolved
   spec or cannot be read gives everything off.

On top of that, three signals mark a request or session as the space's own,
and restricted, whatever the template says now:

- **The relay.** A restricted space has no network device; its agent reaches
  every server only through the relay, which marks each connection
  (`KNOT-RELAYED/1`) before the agent's TLS. The session is `ViaRelay`. This
  survives server restarts (the agent reconnects the same way) and holds on
  every cluster member, since the agent connects to all of them through the
  relay.
- **The channel.** A process in the space reaches the knot server URL only
  through the egress proxy, which hands the connection to the server's own
  HTTP handler in process. Every request on it is treated as the space's,
  whatever token it carries: a personal token pasted into the space does not
  lift the rule.
- **The cluster.** A request forwarded to another member carries
  `X-Cluster-Space-Id` (and `X-Cluster-Space-Restricted: 1`) behind the
  cluster key, so the receiving member applies the same rule.

A template edit can't add or remove the block (see above), so a running
space's status never changes under it; only its options do.

## Inside the space: the knot API

A request is from the space when it arrives through its channel, or carries
the space's own credential (the agent token or the CLI token the agent hands
to processes in the space). It is decided by identity, not transport: a
request authenticated with the space's own credential gets the allowlist
from wherever it is sent, whether or not the space has ever started or its
agent is online (`middleware.spaceCredentialAllowed`, which reads the
template through `service.SpaceRestrictions`). For a restricted space such a request is
**denied by default** with 403 `this space is restricted: the knot API is not
available from inside it`. New routes are denied with nothing to do. The
allowlist (`internal/middleware/space_restricted.go`):

| Route | Allowed | Why |
|---|---|---|
| `GET /api/spaces/{own}/restrictions` | its own space only | `knot restrictions` inside explains refusals |
| `GET /api/spaces/{own}/custom-field/{name}`, `PUT /api/spaces/{own}/custom-field` | its own space, fields in `update_custom_fields` only | the space's one way to report state |
| `/api/files/...`: listing buckets, reading and writing objects, stat, list, changes, uploads, copy, move, snapshot | only buckets the owner granted to the space, each optionally read-only | file access and sync |
| `GET /health`, `GET /api/ping` | yes | plumbing: liveness checks, nothing about the user |
| `GET /proxy/spaces/{other}/port/{port}` | only a forward recorded for the space (set from outside, or by the template) to exactly that space and port | how forwards granted from outside carry their traffic |

Bucket management (create, delete, share, unshare, transfer, fsck,
share targets) is not on the list. Everything else is refused, including MCP
(`/mcp`, `knot mcp`), chat and the OpenAI-compatible endpoints, scripts and
server-side script execution, running commands or file operations in other
spaces, managing spaces, templates, users, tokens and sessions, the user's
profile (and so its SSH key and service password), port forwards and
tunnels of every kind including stopping one, and `POST /api/events/emit`
(a space raises events through its agent, `CmdEvent`, and only with
`events: true`).

**Bucket grants** reuse the existing per-space restrictions
(`internal/api/space_restrictions.go`). For a restricted space, no bucket
list means no buckets (instead of all of them). The owner, and only the
owner, sets the list from outside, when creating or editing the space (a bucket picker with a
read-only box each, shown for restricted templates; on create the list
goes in the create request, `buckets` on `POST /api/spaces`, checked as
`set_buckets` checks it before anything is saved, so a bucket that can't be
granted, or a list for a space created for another user, refuses the create
and no space is made), or with
`knot space restrict <space> --set-buckets --bucket NAME[:ro] ...`: the list
given replaces the space's, so buckets are added, removed or made read-only
directly (`set_buckets` on `POST /api/spaces/{id}/restrict`; refused from
inside a space, where restrictions only narrow, and refused with 403 `only
the space's owner can set its bucket list` for anyone but the owner, such
as a user the space is shared with or one with manage spaces, who may
still narrow it). Narrowing resolves bucket names as the space reaches
them, so a restricted space granted none can't be narrowed into one.
Lifting the restrictions
(`knot space restrict --clear`, `DELETE /api/spaces/{id}/restrictions`)
is the owner's alone too, on any space: on an ordinary space it gives back
all of the owner's buckets, so anyone else gets 403 `only the space's
owner can lift its restrictions` (the web interface offers it to the owner
only). It leaves a restricted space no buckets and never touches its
template's restrictions. A read-only grant refuses every
write into the bucket: put, patch, delete, copy or move into it, uploads and
snapshots into it.

## Inside the space: the agent link

The link keeps working for registration, health and state reports, logs,
the egress stream, and servicing requests that come from outside: terminal,
SSH, web ports, code-server, VNC, run command, file copies and sync, scripts
run from outside, port forwards set up from outside, VS Code Remote-SSH.

Commands the space's agent initiates, for a restricted session
(`agent_server.restrictedCommandAllowed`):

| Command | Restricted | Note |
|---|---|---|
| `CmdUpdateState` | allowed | health, usage, ports |
| `CmdSSHPortAuthResult` | allowed | audit of SSH logins made from outside |
| `CmdLogMessage` | allowed | kept for the log view and mirrored to the owner's log sinks (Knot Pro), as for any space |
| `CmdPortForwardNotify` | allowed | refreshes the forward list in the UI |
| `CmdTunnelPortConnection` | allowed | carries a `knot port <space> <space-port> <local-port>` link run outside |
| `CmdEgressConnect` | allowed (relayed sessions only) | the egress proxy |
| `CmdUpdateSpaceVar` | fields in `update_custom_fields` only | refusal returned to `knot agent set-field` |
| `CmdGetSpaceVar` | fields in `update_custom_fields` only | refusal returned to `knot agent get-field` |
| `CmdResolveUserSecret` | only with `user_secrets: true`, then Pro's own checks | a refusal is audited (Pro: User Secret Access, with the space, its owner and the secret asked for, never a value) |
| `CmdUpdateSpaceNote` | denied | |
| `CmdSpaceStop`, `CmdSpaceRestart` | denied | stop and restart are commanded from outside |
| `CmdAddPortForward`, `CmdRemovePortForward` | denied | the server records forwards set from outside |
| `CmdRegisterMethods`, `CmdUnregisterMethods` | denied | |
| `CmdEvent` | only with `events: true` | otherwise answered with the refusal, see Events |
| `CmdPeerRequestIntro` | denied | no direct peer path (Knot Pro peer mesh); forwards go through the server |
| anything else | denied | |

The SSH private key is delivered at registration and with authorized-key
updates only with `ssh_key: true`; public keys always go.

At registration the agent's offers of a direct peer port and of a log sink
(both Knot Pro) are dropped (`agent_server.dropRestrictedOffers`): a
restricted space has no network for a peer path, and a sink would receive
the owner's other spaces' logs. Restricted containers are also started with
`KNOT_PEER_PORT=0`, so no peer port is published or listened on.

In the space, the knot CLI's `port forward`, `port stop`, `port throttle`,
`tunnel` and `tunnel stop` get the refusal from the agent (`this space is
restricted: port forwards and tunnels are set up from outside it`); listing
forwards and tunnels works.

**Server secrets.** No path from inside a space reads a server secret
(Pro's Vault/1Password providers): `knot secret`, `knot.secret` and agent-side
scripts resolve personal secrets only, over `CmdResolveUserSecret`; the server
secret library exists only in server-side script environments. The one
indirect path, an event from the space running an owner's script sink, is
closed unless the template sets `events: true` (and is then the template
author's choice).

### Events

An event can run the owner's event sinks, scripts included, on the server,
so enabling events lets the space trigger whatever those scripts do, with
their access. Off, the server answers a restricted space's `CmdEvent` with
`this space is restricted: events are not enabled for it (events: true in its template's restrictions)`
(`netrestrictenv.EventRefusal`) and raises nothing.

The agent does not know the option: it forwards every event and passes the
server's answer on. The agent's local `POST /event` answers 403 with the
reason, `knot event` prints it and exits 1, and `knot.event.emit()` raises
with it. An agent connected to several servers succeeds when one raised the
event, and returns the refusal when none did and one refused.

On the wire the refusal is `EventReply.Error`, empty for a raised event;
`msg.SendEvent` turns it into a `*msg.ServerRefusal`.

An event from a restricted space is raised exactly as one from an ordinary
space: as the owner, with the space's id. Raising an event is not audited
for any space (sink failures are); a refused one is logged as a server
warning (`refused an event from a restricted space`).

## From outside the space

Everything works under the user's existing permissions, unchanged: SSH and
web terminals, file transfers and sync, remote command execution, scripts,
start/stop/restart, editing settings and custom fields, logs and usage.
Granting buckets is the owner's alone (see Bucket grants). Port forwards set up from outside, or by the template, are a
grant to exactly that destination and port, while they exist: the server
records a restricted space's forward itself once the agent runs it (an apply
records only those running afterwards, never one that failed to start), and
`service.ForwardGranted` treats every recorded entry as a grant.

- Asked for with `persistent`, the forward is recorded as kept, listed as
  persistent, and restored when the agent next starts.
- Asked for without it, the entry is recorded with `temporary: true` (in the
  existing `port_forwards` JSON, so no migration), listed as not persistent,
  and never handed to an agent to restore. It is dropped, and the grant with
  it, when the space is stopped (each runtime's stop, and
  `spaceutil.MarkSpaceStopped`) and when the space's agent registers for the
  first time since it started (`Register.FirstRegistration`): an agent
  restart, or the space starting again. A reconnect of a running agent to
  one server, or to a server that restarted, keeps it, since the agent still
  runs the forward.
- The end of one agent session does not drop it: the agent connects to
  every server of the zone and each tracks only its own session, so no
  server can tell that it held the last one; the next first registration
  does it instead.
- `knot space port stop` removes either kind at once.
- After a server crash while the space stops, a temporary entry can remain
  recorded until the space's agent next registers.

The space can neither create, widen nor stop one: nothing it can write (its
agent's commands, its credential, its custom fields) changes the recorded
forwards or the template's, which are all `service.ForwardGranted` reads; an
agent claiming a first registration can only drop temporary entries. A
forward from a restricted space to another of the owner's spaces (say its
port 3306 to a database space) works.

## Network pieces

| Runtime | Network | Agent's channel to the server |
|---|---|---|
| docker, podman | `NetworkMode: none` | unix socket in a read-only bind-mounted directory (`KNOT_AGENT_DIAL=unix:/run/knot/agent.sock`) |
| Apple containers | `--network none` | reversed: the agent listens on `/tmp/.knot-agent.sock`, published to the host with `--publish-socket`; the server's relay dials it |
| KVM | no NIC | vsock to the host (`KNOT_AGENT_DIAL=vsock:2:<port>`) |

- **Relay** (`internal/agentapi/relay`): reads a preamble naming the agent
  endpoint wanted, checks it is this server's or a zone member's,
  writes the `KNOT-RELAYED/1` marker and pipes. This server's own endpoint
  is dialled at its local agent listener (loopback for an unspecified
  address), since the host may not reach itself by the advertised name. The agent's own TLS,
  pinning and registration run end to end. Per-source limits (container id
  from the peer's cgroup, vsock CID, or Apple space id): 64 connections and
  16 awaiting a preamble per source, 4096 and 1024 per server; 5 s preamble
  timeout, 10 min idle timeout.
- **Egress proxy**: the agent serves HTTP CONNECT, plain HTTP and SOCKS5 on
  `127.0.0.1:3128` (`KNOT_EGRESS_PROXY_PORT`) and sets the proxy variables;
  each connection is a `CmdEgressConnect` stream. The server decides: the
  knot server URLs of the zone are served in process (the channel), agent
  endpoints are refused, anything else must match `allow`, is resolved by
  the server and refused when it resolves to a loopback, private,
  link-local, CGNAT, multicast, documentation or metadata address unless the
  entry names that address. 64 connections per space, 4096 per server,
  15 min idle, 10 s dial. Decisions are audited as `Space Egress`
  (aggregated per minute), except connections to the knot server itself
  (the in-process channel), which are deliberately not recorded as egress:
  they are the knot API, audited where the request is done.
- **DNS**: a `resolv.conf` naming 127.0.0.1; the agent's resolver answers
  local names and NXDOMAIN for the rest, so tools fail fast.
- **The agent binary** cannot be downloaded: docker/podman copy it into the
  created container, Apple bind-mounts a per-space copy, KVM carries it on
  the cloud-init seed.
- **Protocol limits**: agent messages are capped at 1 GiB, and at 64 KiB
  with a 5 s deadline before the agent has authenticated.
- Server flags: `--restricted-socket-dir`, `--restricted-selinux-relabel`,
  `--restricted-vsock-port` (0 turns restricted KVM spaces off). The whole
  socket directory is mounted into every restricted container, so it must be
  used only by knot (no other sockets in it) and not shared by two servers on
  one host.
- The agent runs with `KNOT_PEER_PORT=0` (with the proxy variables): no peer
  port, since there is no network for a direct path.
- A server whose agent certificate differs from a member's (different
  encryption key) logs a warning: agents pin the certificate of the server
  that started them.

## What the template author must not contradict

Kept because the feature cannot work otherwise:

- docker/podman/Apple: `network`, `ports`, `dns` and `add_host` are refused
  (the container has no network; docker rejects the last two with network
  `none`).
- docker/podman/Apple: no volume at or above the agent binary
  (`/usr/local/bin/knot`: so not `/usr/local/bin`, `/usr/local`, `/usr` or
  `/`), as the agent is copied or mounted there (`container.MountCovers`).
- docker/podman: no volume exactly at `/run/knot` (the socket directory) or
  `/etc/resolv.conf`, which are mounted in; a volume above them is fine, the
  deeper mount wins.
- Apple: no volume at or above `/etc/resolv.conf`, nor at or above
  `/tmp/.knot-agent.sock`, where the agent's socket is published (so not
  `/tmp`, nor `/etc`, nor `/`).
- The volume rules are `container.RestrictedVolumeRefusal`, one place for
  both checks: template saves (create, update, import, restore) and the
  validate endpoint refuse them (`specvalidate.ValidateRestrictions`, which
  skips `${{ }}` entries and YAML it can't read before resolution), and the
  start checks the resolved spec (docker `checkRestrictedVolumes`, Apple
  `checkRestrictedSpec`), refusing with a `service.StartRefusedError` (HTTP
  400). The generic `container` platform runs on whichever runtime the node
  has, so a save applies both sets of rules; its start applies the
  runtime's.
- KVM: no `network` block (the VM has no NIC; the template stores network
  mode `none`).
- A kept KVM domain with a NIC is redefined before a restricted start.

Everything else the author mounts or grants is their choice, including host
paths (container volumes, KVM disks) and host devices on every platform, and
`privileged` and `cap_add` on docker/podman. knot refuses none of them in a
restricted template.

Warning, for the docs and for template authors: whatever the template hands
the space comes under the control of whatever runs in it, e.g. a
prompt-injected agent.

- `privileged` gives every capability and the host's device nodes; a live
  test read the host's root filesystem from a privileged restricted space.
- A host device or disk passed through gives the space that device.
- A network card passed through to a VM gives the space a network outside
  knot's egress proxy and allow list.
- Host paths expose those paths.
- `cap_add` gives the capabilities listed.

Use them only when the space needs them.

## Placement

Nodes gossip `restricted`: the runtimes they can run restricted spaces on.

| Template platform | Eligible nodes |
|---|---|
| docker | Linux with docker on a local unix socket |
| podman | Linux with podman on a local unix socket |
| apple | macOS with Apple containers |
| container | Linux with docker or podman, or macOS with Apple containers (never docker or podman on a Mac) |
| kvm | Linux with KVM and vsock |

Otherwise the space is refused with the reason, never started with a
network.

## Cluster behaviour

A restricted space reaches every server of its zone through the relay of the
server that started it. While that server is down the space is unreachable;
when it returns, the agent reconnects to all of them.

## Known limits

- A custom field's value is limited to 1 MiB on every path (API, agent,
  pools, stacks, restore, template defaults).
- An event from a space is limited to about 8 MiB after encoding; the
  agent's local `/event` answers 413 when over.
- Server log lines for refusals and allowed egress are rate limited
  (`loglimit`): the first, then at most one per 10 s per space (per space and
  host for allowed egress) with a count of those left out. Refused
  commands, custom field reads and events are only in the server log; the
  audit log records egress decisions (`Space Egress`, aggregated) and, in
  Pro, refused personal secret requests (User Secret Access). Other
  refusals (a knot API request from inside, an update to a custom field not
  in `update_custom_fields`) are answered to the space and not logged.
- Only proxy-aware software gets out; Git over SSH needs a SOCKS
  `ProxyCommand`.
- Docker Desktop, a runtime over TCP, and docker/podman on macOS cannot run
  restricted spaces.
- KVM: any VM with a vsock device can connect to any vsock listener on the
  host; keep the host free of other vsock listeners. VMs reach only the
  host's listeners, not each other: vhost-vsock drops guest packets whose
  `dst_cid` is not the host's CID (`vhost_vsock_handle_tx_kick`, "Only accept
  correctly addressed packets"; commit 8a3cc29c316c "vhost/vsock: accept only
  packets with the right dst_cid", Linux 5.5). The KVM test host runs
  7.0.0-48-generic. Before 5.5 only `src_cid` was checked, but the packet
  still went only to host sockets, never to another guest.
- Wildcard entries leak data through DNS (the server resolves whatever name
  is asked for). Prefer exact names.
- An allowed destination is as open as that service is; knot checks host
  and port, not content.
- Scripts in the space cannot use knot's API libraries or fetch script
  libraries from the server; MCP, chat and `knot mcp` do not work inside.
- Public web tunnels and the VS Code tunnel connect from inside and do not
  work.
- Behind a shared ingress or load balancer, allowing another site served on
  knot's address and port lets the space reach knot through it (the ingress
  picks knot by SNI/Host), as an ordinary client judged only by its
  credential; knot cannot tell by address. Do not allow destinations that
  share knot's ingress address and port. An allow entry that resolves to the
  knot server's own address on its listen or URL port, or to the address the
  server URL or a zone member's URL resolves to on that URL's port, is served
  in process like the server URL. Not covered: another cluster member reached
  directly at its own address and listen port when the zone's URLs are names
  on a different port (behind an ingress on 443, say); knot cannot tell that
  address is a knot server. It is private, so reachable only when an entry
  names it as an IP literal. Do not allow knot servers' own addresses.
- A process in the space can still kill a forward's listener locally; there
  is just no supported command for it.

## Upgrading

Saves check more than before: a template or space created by an earlier
version with a custom field value (or template default) over 1 MiB, or a
KVM `devices` entry in a form now refused (`usb_002_003`, upper-case node
device names such as `USB_1_1`), cannot be saved again until fixed, and a
restore skips it with its name in the errors. Fix them before upgrading or
after.
