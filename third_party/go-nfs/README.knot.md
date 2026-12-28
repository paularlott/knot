# go-nfs (patched for knot)

A copy of [github.com/willscott/go-nfs](https://github.com/willscott/go-nfs)
at v0.1.1 (22 December 2026; Apache-2.0, see LICENSE), used through a
`replace` in knot's go.mod by `internal/nfsserver`. Only the library sources
are kept, with those of upstream's tests that need neither its `helpers`
nor a dependency knot does not have (see Tests below): no examples or
helpers.

knot serves NFSv3 and NFSv4.0 (`Server.EnabledNFSVersions`), and uses
upstream's concurrent request handling (`Server.ConcurrentHandlers`) and
graceful `Server.Shutdown`. The changes below are each marked `knot:` in
the code.

Not taken from upstream:

- The file an NFSv4 OPEN for writing keeps until its CLOSE (v0.1.1:
  `nfs4HeldFile`, `openFile`, `heldFile`, `downgradeOpen`). It is for
  filesystems that check a file's mode when it is opened, so that a file made
  0444 and then written, as git makes its objects, can be. knot's does not
  check it (`TestWriteReadOnlyFile` in `internal/nfsserver`), and holding the
  file does harm there: a file opened for a write is counted as a write on its
  way until written or closed, and a rename waits for those, so from a Mac
  writing a temporary file and renaming it over one held open took 5
  seconds. Its writes are also answered FILE_SYNC with no Commit, so as
  saved when they are not.
- NFS4ERR_OLD_STATEID for a stateid with an earlier seqid (v0.1.0:
  `findCurrentLocked`, which here refuses only one not given out yet). A
  client whose connection is cut before the reply sends its LOCK or LOCKU
  again, with the seqid it had, and upstream has no replay cache to answer
  it from. The Mac's client, refused, starts its recovery and never finishes
  it: the mount hung for good.
- hidden and system left out of the attributes supported (v0.1.1): see
  SETATTR below.
- Its `helpers` (the caching handler), which knot does not use.

Both versions:

- A RENAME or REMOVE waits (for up to 10s) until the requests read before
  it on its connection are handled (`conn.waitEarlier`). Requests are
  handled concurrently, so one could be made before those the client sent
  first: a client writes a file and renames it over another without waiting
  between, and the rename moved the file before the writes reached it, so
  others read it without them (empty, or with a gap).
- A panic in a request's handler is recovered and answered with a system
  error, logged with its stack (`conn.callHandler`), as upstream's open
  PR #151 proposes; upstream let it end the process.
- A file's ctime, and NFSv4's change attribute and time_metadata, come from
  a FileInfo implementing `ChangeInfo` (the version saved), not from its
  size and modification time: a version replaced by another with the same
  of both stayed cached by clients, who saw no change.
- READ answers with the size, end of file and (NFSv3) attributes of the
  version it read, from a file implementing `VersionedReader`; upstream
  took them before reading, so a file replaced in between was answered with
  one version's bytes and another's attributes, which the client then kept
  as that version's.
- `Server.Authorize` can refuse a call by its RPC credential
  (`knot_authorize.go`): with NFS3ERR_ACCES, NFS4ERR_ACCESS on a COMPOUND's
  first operation, or MNT3ERR_ACCES, and AUTH_TOOWEAK for the MOUNT calls
  that have no status.
- A denied call is answered as RFC 5531 has it (`response.writeHeader`,
  `AuthError`, `RPCMismatchError`): upstream wrote its own ResponseCode
  where the reject_stat goes, and what follows it little endian.
- Each reply is written by the goroutine that handled its request, under a
  lock (`conn.writeReply`), rather than handed over a channel to a goroutine
  that wrote replies: one goroutine wake-up fewer per request. The
  connection's handlers are waited for before it is closed, so a reply is
  never written after.

NFSv3:

- LOOKUP answers NOENT only for a name that is not there or cannot be (one
  the filesystem refuses as invalid), ACCES for one not allowed and
  NAMETOOLONG for one too long; another error (the filesystem unable to
  answer for a moment) is IO. Upstream answered every error NOENT, which
  clients take, and cache, as the file being gone.
- WRITE, CREATE and SETATTR of a file that can't be looked at or opened
  answer the error's own status (ACCES only for one not allowed), IO for a
  filesystem unable to answer for a moment; upstream answered ACCES, so a
  program was told "permission denied" while the server restarted.
- READDIR/READDIRPLUS cookies are a hash of the entry name, and a listing is
  in cookie order, so a client resuming after entries were removed (Linux
  `rm -rf`) carries on where it was instead of skipping entries. Listings are
  always read afresh; no cookie verifier is used. (`getDirListing`,
  `cookieFor`; NFSv4 keeps upstream's `getDirListingWithVerifier`.)
- An UNCHECKED CREATE of a file that exists leaves it as it is, applying only
  a size given, as Linux's server does. Upstream creates the file again,
  emptying it, so an open with O_CREAT by a client without the file cached
  (`dd conv=notrunc`, `>>` in a shell) loses its content.
- A filesystem implementing `Committer` gets UNSTABLE writes and a call on
  COMMIT, rather than every write being answered FILE_SYNC and COMMIT doing
  nothing.
- Filesystem errors from create, mkdir, rename, symlink and remove map to
  their NFS status (`statusFromError`): cross-device, is/not a directory,
  quota, invalid name and so on, where upstream reports IO or ACCESS.
  (Upstream's RMDIR now finds a directory not empty itself.)
- SETATTR of a file that can't be looked at (its server unreachable, say)
  reports the error (`SetFileAttributes.Apply`); upstream answered OK
  though nothing was set.
- READ and WRITE sizes offered are 1MB (`maxTransfer`), within the 16MB a
  request may be; upstream offers 1GB. A READ asking for more is answered
  with 1MB, where upstream answers up to 16MB (`MaxRead`): a client sending
  many and not taking the replies had the server hold that for each.

NFSv4.0:

- READDIR uses the same name-hash cookies, so a listing that changes between
  calls is resumed correctly instead of refused (BAD_COOKIE) or skipped.
- WRITE and COMMIT use `Committer` as NFSv3 does. CLOSE saves nothing:
  clients save before the program's close() returns, and send CLOSE later,
  when the handle can name another file's content (a file written and
  renamed over another, whose name is then opened and written afresh).
  Saving at CLOSE, as knot did before, saved that file half-written.
- SETATTR, and the attributes given to OPEN and CREATE, accept owner,
  owner_group (by number), hidden and system, which are listed as supported:
  macOS sets hidden on everything it creates. Upstream lists owner and
  owner_group and refuses them, and since v0.1.1 no longer lists hidden and
  system.
- CREATE makes symbolic links (NF4LNK) where the filesystem can; upstream
  refused them.
- CREATE of a folder sets the attributes given (its mode, from
  `mkdir -m`), as NFSv3's MKDIR and NFSv4's OPEN do; upstream dropped them,
  so every folder got the default mode.
- CREATE of a name that exists answers NFS4ERR_EXIST (RFC 7530 18.4.4);
  upstream answered every CREATE of a folder that existed as if it had made
  it. NFSv3's MKDIR answers EXIST for a file of that name too, not only a
  folder. Both check and make under a lock on the name (`createlock.go`),
  so of clients racing to make a folder one does and the others are told
  it exists.
- Open and lock state follows its file. On a RENAME, NFSv4's or NFSv3's,
  it moves to the new path (`nfs4StateManager.rename`), and what the rename
  replaced lets go of its path; on a REMOVE it lets go of the path
  (`removed`), its locks dropped. The lock table follows through
  `LockPaths`, which the in-memory locker implements. Upstream kept state
  under the path it was taken on: the lock stateid of a file renamed while
  locked was NFS4ERR_BAD_STATEID, and the locks of a file removed while
  locked passed to the next file made with its name, where no one would
  release them. The Mac's client, many processes making folders at once,
  renames, removes and remakes the AppleDouble `._` file beside a folder
  while others hold locks on it, and both hung every process using the
  mount: the first sent it reclaiming its opens forever, the second left
  processes waiting forever for a lock.
- A handle that no longer resolves, its file removed, is a ghost: PUTFH
  succeeds, the operations that need the file answer NFS4ERR_STALE as PUTFH
  did, but CLOSE and LOCKU act by stateid, answering NFS4ERR_NOENT for state
  already gone, and the GETATTR after such a CLOSE answers NFS4ERR_NOENT
  (`nfs4OnPutFH`). The Mac's client, letting go of a file it held open
  when it was removed, sends PUTFH CLOSE GETATTR and on any error but
  NOENT sends it again at once, forever (NFS.kext `nfs_vnop_inactive`),
  every process using that folder waiting behind it, and unmounting too.
- An operation on the current filehandle (READ, WRITE, COMMIT, GETATTR,
  SETATTR, READDIR, READLINK) whose file is gone answers NFS4ERR_STALE, not
  NFS4ERR_NOENT, which RFC 7530 keeps for operations that look a name up
  (`nfs4FileStatusFromErr`).
- CLOSE closes the open and never fails for a save, which it does not
  make: a failed CLOSE the Mac's client sends again at once, forever. COMMIT
  reports a failed save, and the Committer keeps what is unsaved.
- A special stateid (all zeros or all ones) where state is needed is
  NFS4ERR_BAD_STATEID (RFC 7530 9.1.4.3), not NFS4ERR_STALE_STATEID, which
  tells the client the server restarted, with one exception: a LOCK for a
  new lock owner under the anonymous open stateid is granted, a lock with
  no open behind it. The Mac's client sends one for a file it has lost its
  open of (one process closing it as another locks it), and any refusal
  starts the recovery below.
- Reclaims are granted, at any time: an OPEN with CLAIM_PREVIOUS opens the
  current file afresh (`nfs4Reclaim`), and a LOCK with reclaim set is a
  LOCK, DENIED if another owner took the range meanwhile. Upstream answered
  NFS4ERR_NO_GRACE, keeping no state across a restart, and the Mac's client,
  told so, starts its recovery again a second later, forever, every process
  using the mount hung: after this server restarts, and after any of its
  stateids is refused. There are no share reservations or delegations that
  a reclaim could contradict.
- Errors map as NFSv3's do (`statusFromError`).
- READ and WRITE sizes offered are 1MB (`maxTransfer`), not 16MB, which with
  the request around it is more than a request may be.

knot's file storage has no hard links, so its `Change` is no `Linker`:
LINK answers NOTSUPP, and link support is reported as none. It is no
`ExportHandler` either: EXPORT (`showmount -e`) names `/` alone, never a
bucket.

Tests: `knot_*_test.go` and `createlock_test.go` are knot's. The others are
upstream's, changed where knot differs: `nfs4_test.go` runs on go-billy's
memfs, without the reclaim (NO_GRACE), hidden and system, and old seqid
tests; `nfs4_state_test.go` is without the old seqid tests;
`nfs4_limits_test.go` reads 1MB at a time. Left out: `nfs_test.go`,
`mount_test.go`, `mount_export_test.go`, `nfs_onlink_test.go` and
`testhelpers_test.go`, which need the helpers, `nfs4_onlink_test.go`, whose
go-billy osfs needs a module knot does not have, and
`nfs4_write_open_test.go`, of the part not taken.

To move to a newer upstream: merge each library source three ways, from
upstream's v0.1.1 to the newer version and to this copy (`git merge-file`),
keep the `createlock*` and `knot_*` files and this one, and check
whether each change above is still needed. A merge without conflicts can still
drop one (v0.1.1 took hidden and system off the list knot had left as it
was): run the tests, and `TestNFSWithTools`, `TestFileSharedFolder` and
`TestFileMultiWriter` of the integration tests from a Mac.
