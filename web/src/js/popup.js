// The first label of a space's web host, <user>--<name>--<port>, made to
// fit the 63 characters DNS allows a label, as the server makes it
// (internal/util/hostlabel): a longer label keeps as much of the name as
// fits, then a hyphen and an FNV-1a hash of the whole name.
const maxLabel = 63;
const hashLen = 8;

function nameHash(name) {
  let h = 0x811c9dc5;
  for (const b of new TextEncoder().encode(name.toLowerCase())) {
    h ^= b;
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(16).padStart(hashLen, "0");
}

// shortName is name in at most max characters: as much as fits, then a
// hyphen and the hash of all of it.
function shortName(name, max) {
  const keep = Math.max(1, Math.min(max - hashLen - 1, name.length));
  return `${name.slice(0, keep).replace(/-+$/, "")}-${nameHash(name)}`;
}

// userPart is a username as the label holds it: one with a dot, which would
// add a label, becomes "0-", up to 24 characters of it with hyphens for the
// dots, a hyphen and its hash.
function userPart(user) {
  user = String(user).toLowerCase();
  if (!user.includes(".")) {
    return user;
  }
  const name = user.split(/[.-]+/).filter(Boolean).join("-").slice(0, 24).replace(/-+$/, "");
  return `0-${name}-${nameHash(user)}`;
}

export function hostLabel(user, name, port) {
  user = userPart(user);
  name = String(name).toLowerCase();
  port = String(port).toLowerCase();
  const full = `${user}--${name}--${port}`;
  if (full.length <= maxLabel) {
    return full;
  }
  return `${user}--${shortName(name, maxLabel - user.length - port.length - 4)}--${port}`;
}

// The label of the host for a space's default web port: <user>--<name>.
export function defaultHostLabel(user, name) {
  user = userPart(user);
  name = String(name).toLowerCase();
  const full = `${user}--${name}`;
  if (full.length <= maxLabel) {
    return full;
  }
  return `${user}--${shortName(name, maxLabel - user.length - 2)}`;
}

// The first label of a host under the owner's own subdomain: <name>--<port>,
// or <name> for the default web port when port is empty.
export function userHostLabel(name, port) {
  name = String(name).toLowerCase();
  port = port ? String(port).toLowerCase() : "";
  if (!port) {
    return name.length <= maxLabel ? name : shortName(name, maxLabel);
  }
  const full = `${name}--${port}`;
  if (full.length <= maxLabel) {
    return full;
  }
  return `${shortName(name, maxLabel - port.length - 2)}--${port}`;
}

// The labels of a space's web host before the wildcard domain: the flat
// forms <user>--<name>--<port> and <user>--<name>, or with perUser
// <name>--<port>.<user> and <name>.<user>. An empty port is the default
// web port.
export function webHostLabels(user, name, port, perUser) {
  if (perUser) {
    return `${userHostLabel(name, port)}.${String(user).toLowerCase()}`;
  }
  return port ? hostLabel(user, name, port) : defaultHostLabel(user, name);
}

export const popup = {
  openTerminal(spaceId) {
    const timestamp = new Date().getTime();
    window.open(`/terminal/${spaceId}`, `spaces_${spaceId}_terminal_${timestamp}`, 'width=800,height=500');
    return false;
  },

  // Open the serial console of a KVM space's VM (login with the owner's
  // knot username and service password).
  openConsole(spaceId) {
    const timestamp = new Date().getTime();
    window.open(`/terminal/${spaceId}/console`, `spaces_${spaceId}_console_${timestamp}`, 'width=800,height=500');
    return false;
  },

  // Open the QEMU display of a KVM space's VM in a noVNC window.
  openVMDisplay(spaceId) {
    const timestamp = new Date().getTime();
    window.open(`/vnc/${spaceId}`, `spaces_${spaceId}_vnc_${timestamp}`, 'width=1024,height=768');
    return false;
  },

  openTerminalTunnel(spaceId) {
    const width = Math.min(screen.width, 900);
    window.open(`/terminal/${spaceId}/vscode-tunnel`, `spaces_${spaceId}_tunnel`, `width=${width},height=400`);
    return false;
  },

  openCodeServer(spaceId, domain, username, spaceName) {
    if (!domain) {
      window.knotToast("Code-server needs a wildcard domain, and this server doesn't have one set.", 'error');
      return false;
    }
    const subdomain = `${window.location.protocol}//${hostLabel(username, spaceName, "code")}`;
    const maxWidth = Math.min(window.innerWidth, 1440);
    const maxHeight = window.innerHeight;
    const portSuffix = window.location.port ? `:${window.location.port}` : '';

    window.open(domain.replace(/^\*/, subdomain) + portSuffix, `spaces_${spaceId}_code_server`, `width=${maxWidth},height=${maxHeight}`);
    return false;
  },

  // The space reports its tunnel's name, so only a name goes in the address.
  openVSCodeDev(tunnelName) {
    if (!/^[\w-]+$/.test(tunnelName)) {
      window.knotToast("The space reported a VS Code tunnel name that isn't valid.", 'error');
      return false;
    }
    const maxWidth = Math.min(window.innerWidth, 1440);
    const maxHeight = window.innerHeight;
    window.open(`https://vscode.dev/tunnel/${tunnelName}`, 'vscodedev', `width=${maxWidth},height=${maxHeight}`);
    return false;
  },

  openVNC(spaceId, domain, username, spaceName) {
    const subdomain = `${window.location.protocol}//${hostLabel(username, spaceName, "vnc")}`;
    const maxWidth = Math.min(window.innerWidth, 1440);
    const maxHeight = window.innerHeight;
    const portSuffix = window.location.port ? `:${window.location.port}` : '';

    window.open(domain.replace(/^\*/, subdomain) + portSuffix, `spaces_${spaceId}_vnc`, `width=${maxWidth},height=${maxHeight}`);
    return false;
  },

  // Open a space's web port, or its default web port when port is empty.
  openPortWindow(spaceId, domain, username, spaceName, port, perUser) {
    const subdomain = `${window.location.protocol}//${webHostLabels(username, spaceName, port, perUser)}`;
    const portSuffix = window.location.port ? `:${window.location.port}` : '';
    window.open(domain.replace(/^\*/, subdomain) + portSuffix, `spaces_${spaceId}_http_port_${port || "default"}`);
    return false;
  },

  openLogWindow(spaceId) {
    window.open(`/logs/${spaceId}`, `spaces_${spaceId}_log`, 'width=800,height=500');
    return false;
  },

};
