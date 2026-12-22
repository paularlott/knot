# knot.user - User management library for Knot server

import knot.apiclient as api
import urllib.parse


def _enc(s):
    """URL-encode a path segment for safe interpolation into a URL."""
    return urllib.parse.quote(str(s), safe='')

def get_me():
    """Get current user details."""
    response = api.get("/api/users/whoami")
    return _parse_user(response)


def get(user_id):
    """Get user by ID or username (lookup by email is not supported)."""
    response = api.get(f"/api/users/{_enc(user_id)}")
    return _parse_user(response)


def list(state="", zone=""):
    """List all users with optional filters."""
    params = {}
    if state:
        params["state"] = state
    if zone:
        params["zone"] = zone

    response = api.get("/api/users", params if params else None)

    result = []
    for user in response.get("users") or []:
        result.append({
            "id": user.get("user_id"),
            "username": user.get("username"),
            "email": user.get("email"),
            "active": user.get("active", False),
            "number_spaces": user.get("number_spaces", 0)
        })

    return result


def create(username, email, password, active=True, max_spaces=0, compute_units=0, storage_units=0, max_tunnels=0, ssh_public_key="", github_username="", file_storage_mb=0, max_buckets=0,
           preferred_shell="bash", timezone="UTC", roles=None, groups=None):
    """Create a new user.

    file_storage_mb and max_buckets set the user's file storage quota and
    bucket limit (0 = no allowance beyond what their groups grant).
    preferred_shell is "bash", "zsh", "fish" or "sh", timezone an IANA name
    such as "Europe/London", and roles and groups are lists of role and
    group IDs.
    """
    body = {
        "username": username,
        "email": email,
        "password": password,
        "roles": roles or [],
        "groups": groups or [],
        "active": active,
        "max_spaces": max_spaces,
        "compute_units": compute_units,
        "storage_units": storage_units,
        "max_tunnels": max_tunnels,
        "file_storage_mb": file_storage_mb,
        "max_buckets": max_buckets,
        "ssh_public_key": ssh_public_key,
        "ssh_private_key": "",
        "github_username": github_username,
        "preferred_shell": preferred_shell,
        "timezone": timezone
    }

    response = api.post("/api/users", body)
    return response.get("user_id")


def update(user_id, username=None, email=None, password=None, active=None, max_spaces=None, ssh_public_key=None, github_username=None,
           compute_units=None, storage_units=None, max_tunnels=None, file_storage_mb=None, max_buckets=None):
    """Update user properties.

    Only the given arguments change; every other field (quotas, roles,
    groups, shell, timezone, ...) keeps its current value.
    """
    current = api.get(f"/api/users/{_enc(user_id)}")

    body = {
        "username": username if username is not None else current.get("username"),
        "email": email if email is not None else current.get("email"),
        "service_password": "",
        "roles": current.get("roles") or [],
        "groups": current.get("groups") or [],
        "active": active if active is not None else current.get("active", True),
        "max_spaces": max_spaces if max_spaces is not None else current.get("max_spaces", 0),
        "compute_units": compute_units if compute_units is not None else current.get("compute_units", 0),
        "storage_units": storage_units if storage_units is not None else current.get("storage_units", 0),
        "max_tunnels": max_tunnels if max_tunnels is not None else current.get("max_tunnels", 0),
        "file_storage_mb": file_storage_mb if file_storage_mb is not None else current.get("file_storage_mb", 0),
        "max_buckets": max_buckets if max_buckets is not None else current.get("max_buckets", 0),
        "ssh_public_key": ssh_public_key if ssh_public_key is not None else current.get("ssh_public_key", ""),
        "ssh_private_key": "",
        "github_username": github_username if github_username is not None else current.get("github_username", ""),
        "preferred_shell": current.get("preferred_shell", ""),
        "timezone": current.get("timezone", ""),
        "totp_secret": current.get("totp_secret", "")
    }

    if password is not None:
        body["password"] = password

    api.put(f"/api/users/{_enc(user_id)}", body)
    return True


def set_ssh_public_key(ssh_public_key, github_username=None):
    """Set the current user's SSH public keys."""
    if github_username is None:
        current = api.get("/api/users/whoami")
        github_username = current.get("github_username", "")

    api.put("/api/users/whoami/ssh-public-key", {
        "ssh_public_key": ssh_public_key,
        "github_username": github_username
    })
    return True


def set_ssh_private_key(ssh_private_key):
    """Set the current user's SSH private key."""
    api.put("/api/users/whoami/ssh-private-key", {
        "ssh_private_key": ssh_private_key
    })
    return True


def delete(user_id):
    """Delete a user."""
    api.delete(f"/api/users/{_enc(user_id)}")
    return True


def link_user(user_id, linked_user_id):
    """Grant one user the ability to become another.

    The linked user joins user_id's become-list: that account can switch
    its session into the linked user from the profile menu and flick back
    to its own. One way — the linked user cannot become user_id. Requires
    the link_users permission.
    """
    api.put(f"/api/users/{_enc(user_id)}/linked-users/{_enc(linked_user_id)}")
    return True


def unlink_user(user_id, linked_user_id):
    """Remove one user from another's become-list.

    The unlinked user's own list is untouched. Requires the link_users
    permission.
    """
    api.delete(f"/api/users/{_enc(user_id)}/linked-users/{_enc(linked_user_id)}")
    return True


def get_quota(user_id):
    """Get user quota and usage."""
    response = api.get(f"/api/users/{_enc(user_id)}/quota")

    return {
        "max_spaces": response.get("max_spaces", 0),
        "compute_units": response.get("compute_units", 0),
        "storage_units": response.get("storage_units", 0),
        "max_tunnels": response.get("max_tunnels", 0),
        "file_storage_mb": response.get("file_storage_mb", 0),
        "max_buckets": response.get("max_buckets", 0),
        "number_spaces": response.get("number_spaces", 0),
        "number_spaces_deployed": response.get("number_spaces_deployed", 0),
        "used_compute_units": response.get("used_compute_units", 0),
        "used_storage_units": response.get("used_storage_units", 0),
        "used_tunnels": response.get("used_tunnels", 0),
        "used_file_storage_mb": response.get("used_file_storage_mb", 0),
        "used_buckets": response.get("used_buckets", 0)
    }


def list_permissions(user_id):
    """List all built-in permissions for a user (permission IDs as integers).

    Plugin-declared grants are separate — see list_plugin_permissions().
    """
    response = api.get(f"/api/users/{_enc(user_id)}/permissions")
    return response.get("permissions") or []


def list_plugin_permissions(user_id):
    """List the plugin permissions a user holds.

    Returns the qualified grant strings (e.g. "plugin.metrics.read")
    resolved from the user's roles; admins hold every grant.
    """
    response = api.get(f"/api/users/{_enc(user_id)}/permissions")
    return response.get("plugin_permissions") or []


def has_permission(user_id, permission_id):
    """Check if user has a specific permission.

    An integer (or the knot.permission constant) checks a built-in
    permission; a string starting with "plugin." checks a plugin grant
    against the user's resolved grants.
    """
    if isinstance(permission_id, str) and permission_id.startswith("plugin."):
        return permission_id in list_plugin_permissions(user_id)
    response = api.get(f"/api/users/{_enc(user_id)}/has-permission", {"permission": str(permission_id)})
    return response.get("has_permission", False)


def _parse_user(response):
    """Parse a user response into a standardized dict."""
    return {
        "id": response.get("user_id"),
        "username": response.get("username"),
        "email": response.get("email"),
        "active": response.get("active", False),
        "max_spaces": response.get("max_spaces", 0),
        "compute_units": response.get("compute_units", 0),
        "storage_units": response.get("storage_units", 0),
        "max_tunnels": response.get("max_tunnels", 0),
        "file_storage_mb": response.get("file_storage_mb", 0),
        "max_buckets": response.get("max_buckets", 0),
        "preferred_shell": response.get("preferred_shell", ""),
        "timezone": response.get("timezone", ""),
        "ssh_public_key": response.get("ssh_public_key", ""),
        "ssh_private_key": response.get("ssh_private_key", ""),
        "github_username": response.get("github_username", ""),
        "number_spaces": response.get("number_spaces", 0),
        "number_spaces_deployed": response.get("number_spaces_deployed", 0),
        "used_compute_units": response.get("used_compute_units", 0),
        "used_storage_units": response.get("used_storage_units", 0),
        "used_tunnels": response.get("used_tunnels", 0),
        "current": response.get("current", False),
        "roles": response.get("roles") or [],
        "groups": response.get("groups") or [],
        "linked_users": response.get("linked_users") or []  # accounts this user may become
    }
