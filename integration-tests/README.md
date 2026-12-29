# knot integration tests

Black-box tests that boot a **real knot server** (badgerdb, spaces as docker
containers) and drive it **entirely through the API** — no server mocks, no
direct database access. The same suite runs against the OSS and pro repos;
pro adds the `pro` build tag and extra `pro:*` feature areas. Pro-only tests
are documented in `PRO-TESTS.md` in the pro repository.

## Quick start

```sh
task test:integration        # incremental build, then the full suite
```

While it runs, the feature-matrix report is rewritten live at
`build/test/integration-report.md` — `tail -f` it to watch progress. The
same file is the final pass/fail report: one row per feature area, any area
with no tests shows up as a visible gap.

## Configuration

Copy `.env.example` to `.env`. The knobs:

| Variable | Meaning |
|---|---|
| `KNOT_TEST_RUNTIME` | `docker` (default), `podman` or `apple` containers |
| `KNOT_TEST_IMAGE_NAMESPACE` / `KNOT_TEST_IMAGE` | base image for spaces |
| `KNOT_TEST_DOCKER_CACHE` | registry-cache prefix (default `hub.anaconda.ovh/docker`; falls back to docker hub when the cache is unreachable; empty = docker hub direct) |
| `KNOT_TEST_CONTAINER_HOST` | host address as seen from inside containers |
| `KNOT_TEST_ZONE` | zone name for test servers |
| `KNOT_TEST_POSTGRES` | DSN of a PostgreSQL server; when set, every server runs on its own fresh database there instead of BadgerDB |
| `KNOT_TEST_MYSQL` | the same for MySQL or MariaDB, e.g. `mysql://root:secret@127.0.0.1:3306` |
| `KNOT_TEST_REDIS` | the same for Redis or Valkey, e.g. `redis://:secret@127.0.0.1:6379/0` (no username or TLS, which knot has no settings for); every server gets its own key prefix, `knot_it_<server>_<random>:`, and only the keys with it are removed at the end |
| `KNOT_TEST_KEEP` | `1` = keep servers/data dirs for debugging |
| `KNOT_TEST_WAIT` | `1` = wait for another run on this machine to end instead of refusing to start; the wait counts towards `go test -timeout` |
| `KNOT_TEST_VERBOSE_SERVER` | `1` = stream server logs into the test output |
| `KNOT_TEST_NO_BUILD` | `1` = skip `task build`, use existing `bin/knot` |
| `KNOT_TEST_SPACE_READY_TIMEOUT` | seconds to wait for a space agent (default 600) |
| `KNOT_TEST_NFS_VERS` | the NFS version tests mount with: `4` (4.0, the default) or `3` |
| `KNOT_TEST_FILES_ROOT` | where file storage tests keep the server's storage and their local folders, to test on another disk (default: a temporary folder) |
| `KNOT_TEST_BIG_TREE` | runs `TestFileSyncBigTree`: `1` for 180,000 files, or a number; skipped when unset, as it takes minutes |
| `KNOT_TEST_LOAD` | multiplies the writers and the time spent writing in `TestFileMultiWriter` (default `1`, about 35 seconds; `4` takes about 70), and the time spent writing in `TestFileSharedFolder` (15 seconds at `1`) |
| `KNOT_TEST_PREV_BIN` | the previous release's `knot` binary, for `TestRestoreFromPreviousRelease`, `TestUpgradeInPlace` and `TestUpgradeInPlaceKVM`; unset, they are skipped. Use the released program, e.g. on Linux `/usr/local/bin/knot` copied out of the `paularlott/knot:<version>` image; for the pro suite, the pro release, as the suite starts servers with `--license`. One built from the tag with this checkout's generated `web/` assets and `legal/` files copied in does for `TestRestoreFromPreviousRelease` only: it embeds this checkout's space agents, so the upgrade tests would not see the agent upgraded |
| `KNOT_TEST_KVM_IMAGE` | path of a cloud image, e.g. `/srv/images/ubuntu-26.04.qcow2`, for `TestRestrictedKVMSpace`, `TestKVMSpacesRestart` and `TestUpgradeInPlaceKVM`; unset, or not on Linux, they are skipped. See [KVM](#kvm) |

### Rootless Podman

Spaces run on rootless Podman (as on a Linux host without Docker) with:

```shell
systemctl --user start podman.socket   # or: podman system service --time=0 unix:///run/user/$UID/podman/knot-it.sock &
export KNOT_TEST_RUNTIME=podman
export KNOT_PODMAN_HOST=unix:///run/user/$UID/podman/podman.sock
export KNOT_TEST_CONTAINER_HOST=host.containers.internal   # the host's own address leads back into the container
export KNOT_TEST_DOCKER_CACHE=docker.io                    # the Podman API pulls without the CLI's registry login
```

Where Podman's default `pasta` networking can't be torn down ("rootless netns: kill network process: permission denied", seen on Ubuntu), stopping a space fails and it can't be deleted: run the API service with slirp4netns instead, for it alone, `CONTAINERS_CONF_OVERRIDE` naming a file holding `[network]` / `default_rootless_network_cmd = "slirp4netns"`.
On Ubuntu 26.04 the cause is the `pasta` AppArmor profile refusing Podman's signal; the fix, as root: put `signal (receive) set=(term, kill) peer=podman,` in `/etc/apparmor.d/local/usr.bin.pasta`, add `include if exists <local/usr.bin.pasta>` inside the profile in `/etc/apparmor.d/usr.bin.pasta` if absent, and reload with `apparmor_parser -r /etc/apparmor.d/usr.bin.pasta`.

### KVM

`TestRestrictedKVMSpace` and `TestKVMSpacesRestart` run beside any `KNOT_TEST_RUNTIME`, each on its own server. Their host needs what a restricted KVM space needs: `virsh` access to `qemu:///system`, `virt-install`, `qemu-img`, an ISO tool (`genisoimage`, `mkisofs` or `xorriso`) and `/dev/vhost-vsock`; also a LAN address and internet access. `TestKVMSpacesRestart` runs four VMs of 2 GB at once, and needs the libvirt network `default`: if that was off before the test, and no other VM is on, it is stopped during the test, to see knot start it, and at the end; otherwise it is left alone. To run them alone:

```shell
KNOT_TEST_KVM_IMAGE=/srv/images/ubuntu-26.04.qcow2 go test -tags integration -count=1 -timeout 30m -v -run '^(TestRestrictedKVMSpace|TestKVMSpacesRestart)$' ./integration-tests/suites
```

The image is copied to a folder under `/tmp`, which libvirt's qemu user can reach, and the VMs' disks are kept there too, so `/tmp` needs a few GB free. The image itself only has to be readable by you, and is not changed. The VMs and their files are removed even with `KNOT_TEST_KEEP=1`.

## How a run works

The harness builds the server and agents with `task build`, pulls the space
image, then boots one shared **default server** with an admin and two users
(pro's built-in tier is capped at two users, so there the admin doubles as
the second user and cross-user checks run from the unprivileged side).
A single **workhorse space** boots lazily and is reused by all read-only
tests — that is what keeps the run fast. Spaces are torn down by background
reapers while later tests run; a test's own server waits for its reapers
before it stops, so that no volumes stay behind. Feature areas that need their own boot-time
configuration (chat, TOTP) or their own servers (cluster, leaf) boot them
inside their tests.

Every container the tests make has `KNOT_INTEGRATION_TEST=1` in its
environment. A run starts and ends by removing the containers that have it, so
those of an interrupted run go; no other container is touched.
`KNOT_TEST_KEEP=1` skips this. As that would remove another run's containers
too, only one run at a time, OSS or Pro and from any checkout, is let start by
a user on a machine: a second refuses, naming the process and folder of the
first, or waits for it with `KNOT_TEST_WAIT=1`.

## What each test proves

Files are numbered in journey order: server → auth → users → spaces →
resources → events → ports → logs → clustering.

### Server & auth

| Test | What it proves |
|---|---|
| `TestHealthEndpoint` | `/health` answers 200 unauthenticated |
| `TestPing` | the authenticated ping endpoint answers |
| `TestServerInfo` | `/api/server` reports version/build info |
| `TestClusterInfo` | a standalone server still lists itself as a cluster node, and not as a leader |
| `TestLoginWrongPassword` | a bad password is refused with 401 |
| `TestLoginLogout` | login mints a session, `WhoAmI` resolves it, logout kills it |
| `TestTokenAuthAndScopes` | API tokens work, scopes restrict them, deletion revokes immediately |
| `TestTOTPSecondFactor` | full TOTP lifecycle on a dedicated `--enable-totp` server: first login reveals the secret, password alone and wrong codes are then refused, the correct code (computed locally with the same RFC 6238 algorithm) logs in, the ±30s window accepts the previous slice but not two ahead, and an admin clearing the secret resets the flow |
| `TestAuthRateLimitAndFlush` | 8 bad passwords block even the correct one, then the admin flush API clears the blocks |
| `TestServerRestartPreservesState` | a restart keeps users and tokens (badger) and the server comes back serving |
| `TestOAuthMCPDiscovery` | an unauthenticated `/mcp` request gets a `WWW-Authenticate` challenge whose protected resource metadata leads to the authorization server metadata and its `/register` endpoint; GET and DELETE `/mcp` are authenticated; API tokens still reach `/mcp` |
| `TestOAuthUnregisteredClient` | the OAuth2 flow for a client that never registered: browser login, authorize, grant, PKCE code exchange, the MCP-scoped token works on `/mcp` but not the API, codes are single use, refresh works, and a wrong verifier is refused |
| `TestOAuthRegisteredClient` | dynamic client registration refuses non-https redirects, the registered client completes the same flow with its name on the grant page, and its codes can't be sent to another redirect URI through authorize or a forged approval, nor with a tampered client_id |

### Users, roles, groups, templates

| Test | What it proves |
|---|---|
| `TestUsersCRUD` | create/get/update/list/delete a user; duplicate username rejected (runs on its own server on pro, which is capped at two users) |
| `TestUserPermissionsEnforced` | a user without permissions cannot create users or write templates, but can still read the template list |
| `TestUserQuotaMaxSpaces` | with `MaxSpaces=1` a second space is refused; quota restored afterwards |
| `TestRolesCRUD` | role create/get/list/update/delete |
| `TestRoleGrantsPermissions` | a role's grants actually unlock those permissions for a holder |
| `TestGroupsCRUD` | group create/list/update/delete |
| `TestTemplatesCRUD` | template lifecycle plus YAML export → import under a new name (the id must change) |

### Spaces

| Test | What it proves |
|---|---|
| `TestSpaceLifecycle` | create/start, update description and custom fields, stop, start, restart — with `echo` proving liveness after each step |
| `TestSpaceStopWhileStarting` | with Docker or Podman behind a proxy that holds up the image pull, or the container's start or stop: a space that is stopped as it starts stays stopped, leaves no container, uses no compute units and hasn't failed to start; one started again, or restarted, runs in one container whatever becomes of the start before; one deleted after the stop, or with its owner, or in a pool that is stopped, leaves nothing either; of the stops, restarts and deletions asked for while a running space is being stopped the last one wins (docker, or podman with `KNOT_PODMAN_HOST` set) |
| `TestSpaceUserIsolation` | user1 cannot read, list, or run commands in another user's space |
| `TestSpaceRenameKeepsVolumes` | a renamed space keeps the volume and folder named after it, a new space with its old name gets its own, and deleting both leaves nothing behind |
| `TestSpaceRootFiles` | a space's folder goes with it, when the space is deleted and when it is moved to another server, though the space's root made what is in it, and what links in it lead to stays. Only a Linux server run by a user other than root shows the difference: Docker Desktop and OrbStack give the files on a Mac to whoever runs knot |
| `TestSpaceStacks` | two spaces in one stack start, stop together, and `DeleteStack` removes both |
| `TestSpaceFiles` | write/read, ranged read, grep, find, sed, search/replace edit, symlink (checked via `readlink`), delete |
| `TestSpaceRunCommandBehaviour` | commands run through a shell (pipes work), stdout+stderr are combined, they run as the space user in its home, failures report errors |
| `TestSpaceMirrorRoundTrip` | `knot space mirror` both ways keeps every byte, mtime, mode and symlink, including a file sent in pieces; reruns copy nothing, `--verify` agrees, deletes follow the source, and empty or missing sources are refused |
| `TestSpaceMirrorFoldersAndWatch` | mirror makes empty folders and copies folder modes both ways, replaces a symlink with a file rather than writing through it, leaves no temporary upload behind, and `--watch` sends new files, new empty folders and deletes, then stops on Ctrl+C |
| `TestSpaceSharing` | a space shared to user1 becomes visible and usable by user1 |
| `TestSpaceTransfer` | a stopped space transfers to another owner and shows under the new owner only |
| `TestRestrictedSpaces` | a restricted space has no network but the egress proxy: plain `curl` fetches https://getknot.dev/ and a local HTTPS site its template allows, and is refused an unlisted site and an unlisted port; the knot API, port forwards, events, custom fields and buckets are limited from inside, and work from outside, also after restarts. Needs `KNOT_TEST_RESTRICTED_IMAGE`, and Docker or Podman on Linux or Apple containers on macOS |
| `TestRestrictedKVMSpace` | a restricted KVM space has no network device but `lo` and no direct route; plain `curl` in it fetches https://getknot.dev/, which its template allows, is refused an unlisted site and reaches the knot server; deleting it leaves no libvirt domain or pool. Needs `KNOT_TEST_KVM_IMAGE` |
| `TestKVMSpacesRestart` | as after a restart of the host: the server is killed (SIGKILL) and two running KVM spaces are switched off while it is down; started again, it boots both within five minutes, with their files, the restricted one still with no network but the egress proxy and the NAT one with its network; a restricted space left running is not restarted, and one stopped before stays off. Needs `KNOT_TEST_KVM_IMAGE` |

### Resources

| Test | What it proves |
|---|---|
| `TestVolumesCRUD` | volume create/get/list/update/delete |
| `TestPoolLifecycle` | a pool provisions a live member space and stopping it scales back to zero |
| `TestScriptsSkillsCommandsCRUD` | create/list/delete for python scripts, skills and slash commands |
| `TestStackDefinitionsAndTemplateVars` | stack definitions (create, fetch by name, validate, delete) and template variables |
| `TestMCPServersCRUD` | MCP server registry entries can be managed |
| `TestSearch` | global search returns results for a known name |
| `TestSpaceUsageHistory` | after disk activity the usage-history endpoint returns sampled points |

### Events, audit, ports, logs

| Test | What it proves |
|---|---|
| `TestEventSinkWebhook` | an event sink subscribed to a custom event receives it as a webhook delivery |
| `TestCustomEventsReachSharedMethods` | in a real space, a private method with `groups` fails to register and the space keeps the methods it had; another user's custom event reaches the methods shared with its group or with everyone but not a private one or one shared with another group, the owner's own event reaches all of them, and a sender without the shared-method permission reaches none, directly or through a space shared with them; events raised inside a space with `knot event` and `knot.event.emit()` count as its owner's and follow the same rules |
| `TestEventsSSE` | the SSE stream carries domain events (a group change produces `groups:changed`) |
| `TestAuditLogRecordsActivity` | an audited action appears in the audit log with the right actor and event |
| `TestPortForwarding` | a forward between spaces carries real data (the SSH banner), throttling applies and is reflected in the port list, stop tears it down |
| `TestSyslogToLogStream` | a syslog line written inside a space reaches the space's log-stream endpoint |

### Dedicated-server features

| Test | What it proves |
|---|---|
| `TestChatOpenAIEndpoint` | a chat-enabled server streams a reply from a fake OpenAI-compatible endpoint |
| `TestSpaceTunnels` | an http tunnel publishes a space web port and proxies real requests to it, and the service behind it never receives knot's own cookies (plain or `__Host-`), only its own |
| `TestWebVNCSignIn` | the session cookie is host-only; a web VNC host signs in through a single-use handoff bound to that host and gets its own host-only cookie; a code can't be replayed or used on another host; signing out ends VNC access |
| `TestHostCookiesBehindTLSProxy` | with an https `server.url` but plain-http requests (a load balancer ending TLS), cookies take the `__Host-` prefix and Secure; a session cookie planted under the plain name is ignored |
| `TestWebPortLongSpaceName` | a space whose `<user>--<name>--<port>` host label would pass DNS's 63 characters is reached at the shortened host the web interface and events give (the name cut, with a hash); the full-length host still routes, and a wrong hash is a 404 |
| `TestWebPortUserDomain` | with `user_domain` set, per-user hosts are served under it and answer 404 under the wildcard domain, the flat hosts still work, the API's URLs use it, other names under it never reach a space, and the space sees the original `Host` |
| `TestSpaceAgentLogs` | what a space's startup script prints, and the agent's own error records, reach both the container's log (`docker logs`/`podman logs`), as printed and once each, and the space's log window. Needs Docker or Podman |
| `TestAgentRegistrationRequiresProof` | a peer with no registration key — or a forged proof — cannot register as a space, gets no secrets, and cannot disturb the live agent session |
| `TestSpaceRestrictions` | a space restricts itself to chosen buckets (read-only refuses writes), can only tighten its restrictions from inside, is confined, and its owner lifts them from outside; a restart clears them |
| `TestFileModes` | the `knot file` command keeps file modes: `cp` both ways, `sync` up, down, two ways and between buckets, a `chmod` alone synced either way; a write that gives no mode keeps it; `admin file restore` brings it back; a mode in the decimal form knot wrote before 0.42 reads as none until `admin file fsck` reports it and `--repair` rewrites it in octal; over a real NFS mount (macOS, or Linux with `nfs-common` and `sudo` without a password), files written by the command show their modes, a file made over NFS keeps its mode through a write and a rename, and a chmod there reaches the bucket; symbolic links sync and copy as links, are links over NFS, and one made over NFS syncs down as a link |
| `TestFileStorageInterchange` | two clustered servers, each with its own database and storage (under `KNOT_TEST_FILES_ROOT` when set): files written on one with `knot file cp` and `sync` (modes and a link), the web interface (an upload gets 0644, an edit keeps the mode), over NFS and, on Knot Pro, S3 (rclone with and without `--metadata`), and a mode `fsck --repair` rewrote, all read the same on the other through `knot file sync`, NFS from macOS, S3, and a Linux space with the bucket mounted over an NFS template volume; files, a chmod and a link written in the space read the same back on the first. macOS only |
| `TestFileSyncBigTree` | with `KNOT_TEST_BIG_TREE`: a tree of 180,000 files syncs with the knot command for this machine and, inside a space, for Linux; a second sync reads no file for its checksum; a watch sees a change and a folder moved in quickly, never walks the whole tree, and can watch every folder (FSEvents on macOS, inotify on Linux); on this machine a two-way sync with nothing changed writes no state, and one with a file changed adds one record to it |
| `TestFileMultiWriter` | two clustered servers, each with its own database and storage, take writes at once from many writers on both: files of their own reach both servers with their content; the same files written by all end the same on both, as one of the versions written; files sharing content (empty ones too) keep it while the other server deletes some; many writers making the same new folders at once over NFS each finish, the folders made once; a file held open and locked over NFS while the nfs-server restarts is written, unlocked and locked again (not locked with NFSv3 on macOS, mounted without locks); writes over NFS mounts of both servers do the same as over the API (NFS parts on macOS, or Linux as for `TestFileModes`); afterwards `fsck` finds nothing and neither server logged a file, NFS or cluster error. `KNOT_TEST_LOAD` scales it |
| `TestNFSWithTools` | a bucket mounted over NFS (macOS, or Linux as for `TestFileModes`) used with `tar`, `rsync` and `git`: a tree of text files, scripts, a private file, a 5 MB file, links (one dangling), empty folders and old times goes in and out with `tar -p` and `rsync -a` the same, content, modes, links and times; `rsync` then finds nothing to do, sends one changed file alone and `--delete` removes; a git repository on the mount commits, repacks and passes `fsck`, and a bare one there is cloned, pushed to and cloned again |
| `TestFileSharedFolder` | one folder used as shared data by everything at once: four NFS clients (two on each of two clustered servers, each with its own nfs-server), the API and `knot file cp` on both servers. They write files of their own, all write the same few files (over NFS in place and by renaming a temporary file over), change their own parts of 24 MB files in place, and read throughout. Nothing hangs or fails; API reads are always a whole version; NFS reads are a whole version, or, when the file is replaced as it is read, runs of versions' bytes split where a newer version arrived, or not found or a stale handle (counted), never bytes no version had there (but for a zero byte where the replaced version ended, or zeros from there to byte 512, which macOS's own NFSv3 client puts there: allowed there only, and counted); NFS writes made stale by a rename over them are counted; both servers end with every file as last written, the shared files as a version written; a large file changed by one server's clients keeps every client's last change, one changed through both servers holds a written change in every part (a close reporting its save deferred is counted); every NFS client then sees what the servers hold; fsck is clean. Needs NFS as `TestFileModes` does |
| `TestFileServersKilled` | two clustered servers, written through the API of each and an NFS mount of each (files of their own, a few files shared by all, a 16 MB file changed a part at a time in place, every NFS write fsync'd), while each nfs-server and each server in turn is killed with SIGKILL and started again, and at the end a server and its nfs-server together. Nothing hangs; writes fail only while what they go through is down, and every writer's succeed again after the last kill; both servers end with the same files; every file and part holds its last acknowledged write or one tried after it (after failed writes, blocks of those over it, counted), never an older one or none; the shared files hold a version written; each mount then reads what the servers hold; fsck is clean and no process panicked. Needs NFS as `TestFileModes` does |
| `TestFileSnapshot` | two clustered servers, each with a folder of 40 files rewritten through its API as fast as one client can, one file at a time in an order unlike the files' own (write k to file 7k mod 40), while `knot file snapshot` copies the folder on that server ten times. Every snapshot holds, for each file, its last write numbered no more than the newest write the snapshot holds, so it is of one moment, which a copy made a file at a time is not once a write lands while it is made; each has its manifest; both servers end with every snapshot, every file of which reads back from both; refusals (an existing destination, into itself, nothing there) write nothing; fsck is clean |
| `TestFileSyncProject` | a template whose volumes' `sync` block keeps `~/src` in step with `code:projects/<space name>/`, starting it as a snapshot of a starter folder. The starter comes down to a new space without the snapshot's manifest; edits in the space go up, an excluded folder does not, and a change in the bucket comes down. In the space, `knot file sync-project start --wait` returns with its project synced, `list` and `status` show it and the template's, the template's cannot be stopped, and a stopped project syncs no more. The space is deleted straight after an edit, before the sync would have noticed it, and one of the same name made: it gets the edits, that last one included, and the bucket's change back, not the starter changed since |
| `TestFileSyncProjectShared` | two spaces started at once from a template syncing one new folder made from a snapshot of a 30-file starter: one snapshot is made (30 files and one manifest), both spaces get every file, and a file written in one reaches the other. A template whose spaces may not use file storage reports its sync job failed, saying why, and the space works on |
| `TestFileSyncProjectKilled` | a space writes files into a synced folder without pause while the server is killed (SIGKILL) and started again, the space's agent is killed (SIGKILL), which takes its container down with it, abruptly, until its runtime starts it again with its files as they were (the writer starting again where it stopped), and the server is restarted with the writer still running: once writing stops the bucket holds every file as the space does, within 90 seconds. The space is then restarted while writing: the new container has every file written before the restart was asked for, none missing. Needs Docker or Podman |
| `TestFileSyncProjectScript` | scripts in a space run sync projects with `knot.files.sync`: a script the agent runs snapshots, moves and stats files with `knot.files`, starts a project from a snapshot and waits for its first pass, and starting it again unchanged leaves it running; a script run with `knot run-script` reads its status over the agent's socket and stops it, the change made just before reaching the bucket, and cannot stop the template's |
| `TestFileSyncLiveInSpace` | `knot file sync --watch` run in a space, with the credential the space gives its processes, follows the server's live updates: a file changed in the bucket from outside reaches the space within 8 seconds, where checking the bucket regularly would take up to 15, and the log does not say live updates were refused. The same holds once the space restricts itself to that bucket, read-only, and locks itself |
| `TestFileSyncDeletesInSpace` | a template's `sync` block, two-way, with the space's home on a volume, passes deletions on however many: 1,500 files deleted in the space over about 3 s all go from the bucket, and as many deleted through the API all go from the space. The bucket folder emptied while the space is stopped is refused when it starts: the space keeps every file and the project's status says why, until the files are back in the bucket |
| `TestFilesNoSync` | a server with `--files-no-sync` warns at start that writes are not forced to disk, takes writes of small and large files, and still has them after it is killed and started again |
| `TestBackupAllUsersBuckets` | a lost server's file storage comes back whole: five users (one disabled, one no longer allowed file storage, one over quota) with 12 buckets, private, empty and shared with a user, a group and everyone, read-only and read-write, holding about 1,370 files (hard names, empty files and folders, links, modes, times, shared content, 24 MB, more than a listing page), with snapshots of a bucket and a folder and snapshot schedules, are backed up encrypted by an account with only the Backup Server permission; after changes of every kind the backup is refreshed with `--prune`, copying only what is new. With the server and its data removed, a new server restored from it says the same of every user, group, role, quota, bucket, share, schedule, snapshot and file, reads back the same bytes, and gives each user the same access with their old password and token, nothing missing or extra; `fsck --deep` is clean and a second restore changes nothing. `admin file restore` puts back a folder and a whole deleted bucket, with modes, times and other metadata. A backup with one file's content missing and another's damaged restores all the rest, names both files and what is wrong with each, and fails, and `fsck --repair --from-backup` with a good one puts it right |
| `TestRestoreFromPreviousRelease` | a backup made by the previous release's `knot admin backup` from its server restores with this build: users, groups, roles, template variables, a template with its jobs, and files; a file mode in the decimal form before 0.42 is rewritten by `knot admin file fsck --repair`. Needs `KNOT_TEST_PREV_BIN` |
| `TestUpgradeInPlace` | the previous release's server is stopped, once cleanly and once with SIGKILL, and this build started on its data: its API token works, and on PostgreSQL and Redis its browser session; users, a group, a role, template variables, a script, a skill, a webhook, a template, a stack definition and spaces keep every value; the space left running comes back with this build's agent and its home volume, and its web port is reached through the wildcard domain; a space stopped before starts with its files; the template makes a new space and saves unchanged; bucket files read back the same and `knot admin file fsck` is clean; of two spaces whose names differ only by case (where the previous release allows them) one is renamed; a second restart changes nothing more. Needs `KNOT_TEST_PREV_BIN` |
| `TestUpgradeInPlaceKVM` | the same with KVM spaces, for a clean stop and without the web port, on a server of its own. Needs `KNOT_TEST_PREV_BIN`, Linux with libvirt, and `KNOT_TEST_KVM_IMAGE`, the path of a cloud image (qcow2), which is copied to a folder under `/tmp` |

### Clustering

| Test | What it proves |
|---|---|
| `TestClusterGossip` | two servers gossip over TCP: a user and a template created on one node are usable on the other — replication both directions |
| `TestClusterSharedURL` | two servers with one `server.url`, behind a proxy that always sends to the first, and a wildcard domain, over TCP gossip and over HTTP gossip: through the first, a space on the second starts, restarts, stops and is deleted, and a volume there starts and stops, each request reaching the first server once; a stack on the second and a pool on both are run by the servers their spaces are on, with one container and one volume each; `knot admin refresh-base-images` refreshes both |
| `TestClusterStartLog` | two servers in one zone, over TCP gossip and over HTTP gossip: the start-up log of a space on the first, read through the second, by a log opened before the start and by ones opened after. A start whose image can't be had is there line by line as it happens and says why, once and in order, and after a second one only that is in a newly opened log and in `knot space logs`; a start that works is followed by the agent's own log, the same on both servers from its first line, with what the startup script prints and nothing missing or twice; and still so on the first after the second has crashed and come back, which then has the whole log of a space started meanwhile (docker or podman) |
| `TestClusterStartFailed` | two servers in one zone: a space whose image can't be had is `start_failed` in the space and the list on both, never seen as only stopped first, and "Failed to start" in `knot space list`; it stays so when its server restarts, where the log window says that the start-up log is gone, and when its template changes. A new start clears it; one that the user stops before it fails leaves it cleared, one cut short by a crash of its server sets it, and one that works, and a stop after that, leave it cleared (docker or podman) |
| `TestClusterRestartWebPort` | one of a zone's two servers restarts: from when it is back, a running space's web port asked for through it is served, or answers 503 to try again, and never 404 |
| `TestClusterLostServer` | one of two clustered servers is killed and its storage and containers removed; a space there is refused a start or restart with the reason, though its template doesn't allow migration; a blank server at the same address takes the users, templates, spaces and buckets from the survivor, and holds every file (a few hundred and one of 40 MB) with its content, those deleted meanwhile gone and those added there; the space moves to it, starts and answers; the survivor's own space ran on untouched; with the survivor off the new server serves everything |
| `TestClusterLostServerReturns` | two spaces are moved from a server that is down to the other, refused while their containers still run, and started there with empty volumes; the first comes back with their containers running, as after a restart of its host: those are removed with their volumes, and each space runs once, on the server it was moved to; the one moved back starts empty (docker only) |
| `TestClusterMove` | a stopped space moves between two servers that are up: the old one removes its volume and its folder on a local disk, and only the link of its NFS volume, whose files the space has on the new server (docker only) |
| `TestClusterLocalVariable` | two servers in one zone, a third in another and a leaf: a local variable made on the first is on the second, usable there in a space's template, and a change made on the second is on the first; the third and the leaf never have its value, in their records or anywhere in their databases; shared with all and made local again, it goes from those two while the second server has it throughout; a blank server in place of the second gets it, as does one holding a deleted copy of the same time from before local variables were shared; deleted while the second is down, it goes there too and stays gone after a restart of the first |
| `TestClusterMinSize` | one server of a zone that needs two (`server.cluster.min_cluster_size`) refuses to start a space while it is alone, and leaves it stopped, and no server is shown as leader; once the second server is there the space starts and answers, and both show the leader their logs name |
| `TestClusterReplacedServer` | one of the two servers of a zone that needs both (`min_cluster_size` and `expected_cluster_size` 2) is killed and a blank one joins under a new ID: a space on the other starts within 90 seconds, not only once the lost server's locks are over, after five and a half minutes, and answers; then an admin has the lost server forgotten and it is off the list, which a user who may only view cluster info can't, nor can anyone for the server that runs |
| `TestClusterOneServer` | a clustered server that is the only one of its zone, without peers, the same with `server.cluster.expected_cluster_size` 1, with only itself for a peer, and with a peer that isn't there: a start asked for before the zone has a leader, by the times in the server's log, waits for it and works, when the server is new, after a restart and after a kill, the server is shown as the leader, and the space answers and stops |
| `TestClusterGrows` | a server without peers gets a second that lists it: each has the other alive, one leads and the other follows it, and a space starts and answers on each; the first restarts, still without peers, and the two become one cluster under one leader again, with spaces starting on both |
| `TestLeafOfCluster` | a leaf of one of two servers whose zone needs both: the leaf's space starts, answers and stops with both there, with the other server killed, when the origin has no leader and refuses its own starts but still sends the leaf new templates, and after a restart of the origin with the other server back, once the leaf has synced again |
| `TestClusterLongAbsence` | one of two clustered servers is stopped and its heartbeat aged by 8 days: it refuses to start however often it is tried, with exit code 1 and one message giving both times and the ways on; with `server.cluster.force_start` it warns, starts and joins with its records; without it again it then restarts normally. Needs BadgerDB, whose files it edits |
| `TestClusterTwoZones` | one cluster of a zone of three servers and one of two, each needing two for a leader: the first zone's leader is killed, another of it is elected and spaces start there again; for 70 seconds from the kill the second zone's servers start and stop spaces without a refusal, under the same leader, with no change of leader or refused lock in their logs; the servers of both zones show both leaders before the kill and after it, as the logs have them, and never two for a zone |
| `TestLeafNode` | a leaf server accepts origin credentials, replicates templates, and boots a space of its own |

## What is deliberately not covered

- **The web UI** — every screen; tested manually.
- **OAuth/SSO** — external identity providers and knot's own OAuth2 provider web flow.
- **Dev URL routing** via the built-in DNS server + wildcard domain — manual.
- **1Password** secret provider (Vault is the covered one).
- **TLS** — everything runs over plain HTTP.
- **Runtimes other than docker** — nomad and apple-containers are not exercised by the suite.
- **Storage other than badgerdb** — mysql and redis.
- **The CLI beyond the server** — `knot connect` and the direct-to-database `knot admin` tools (backup, restore, renamezone, setpassword; reset-totp's *behaviour* is covered via its API path in the TOTP test).
- **VS Code tunnels, VNC/terminal web frontends** — need external services or a browser; the underlying TCP proxy is covered by the port-forwarding test.
- **Max-uptime auto-stop** — would need time compression; templates disable it.
- **MCP bridge protocol** — registry CRUD only, not live MCP proxying.
- **Real AI providers** — chat is proven against a local fake endpoint only.
