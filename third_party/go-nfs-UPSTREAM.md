# Patched copy of go-nfs

`third_party/go-nfs` is [willscott/go-nfs](https://github.com/willscott/go-nfs) at commit
`19d471546678bc0ab58ac2de14b043228a4d2468` (master, 2026-11-24, untagged: NFSv4 support is not in a release yet)
with the eight patches below applied; the patch files sit in that directory too. Tests, examples, CI files,
upstream's own docs and the unused `helpers/memfs` package are left out. `go.mod` at the repository root points
there with a `replace` directive.

Delete `third_party/go-nfs`, this file and the `replace` once upstream releases a version with all eight fixes,
then require that version.

## Updating to a newer upstream commit

From the repository root, with upstream checked out at `<upstream>`:

```sh
rsync -a --delete --filter='P *.patch' \
  --exclude .git --exclude .github --exclude example --exclude '*_test.go' --exclude .golangci.yml \
  --exclude README.md --exclude CONTRIBUTING.md --exclude SECURITY.md --exclude helpers/memfs \
  <upstream>/ third_party/go-nfs/
rm -rf third_party/go-nfs/helpers/memfs
git apply --directory=third_party/go-nfs --exclude='*_test.go' \
  third_party/go-nfs/hidden-system-attrs.patch third_party/go-nfs/rpc-auth.patch \
  third_party/go-nfs/accept-retry.patch third_party/go-nfs/create-exists.patch \
  third_party/go-nfs/rename-handles.patch third_party/go-nfs/rename-locks.patch \
  third_party/go-nfs/setattr-stat-error.patch third_party/go-nfs/compound-limits.patch
(cd third_party/go-nfs && go mod tidy)
```

`--directory` is required: run inside `third_party/go-nfs`, `git apply` resolves the patch paths from the
repository root and silently skips them. The patches carry their tests, which `--exclude='*_test.go'` leaves out
of the copy as the `rsync` leaves out upstream's. Run upstream's tests on `<upstream>` with the patches applied,
in that order, before copying; there `git apply` without `--exclude` adds the patches' tests too.

`go mod tidy` drops the requirements of what the copy leaves out: `github.com/willscott/memphis`, which only
`example/osview` imports, its five indirect modules, and the `go.sum` lines of test-only modules. So `go.mod` and
`go.sum` differ from upstream's on purpose, and a rebuild recreates the difference; do not edit them by hand.
Renovate leaves the whole directory alone for that reason (a `packageRules` entry in `renovate.json`); the root
`go.mod` decides the dependency versions the build uses.

Each modified file carries a `(Changed for davdrive; see ../go-nfs-UPSTREAM.md.)` comment (`../../` from
`helpers/`), as the Apache-2.0 licence requires. Leave those lines out of upstream pull requests.

## `hidden-system-attrs.patch`: stop advertising `hidden` and `system`

`nfs4_attrs.go` lists `hidden` (25) and `system` (46) in `supported_attrs`, but `nfs4DecodeSetAttrs` accepts only
`size`, `mode`, `time_access_set` and `time_modify_set`. The macOS NFSv4 client sends `hidden` with every
`CREATE` and `OPEN`-create of a server that lists it, so every new file and directory fails with
`NFS4ERR_ATTRNOTSUPP` (10032), which applications see as `EIO`. The patch drops both attributes from
`nfs4SupportedAttrs` and from the `GETATTR` encoder.

Upstream pull request text:

> **nfs4: stop advertising hidden and system, which SETATTR rejects**
>
> `supported_attrs` lists `hidden` (25) and `system` (46), but `nfs4DecodeSetAttrs` only accepts `size`, `mode`,
> `time_access_set` and `time_modify_set`. The macOS client (macOS 27.2, `mount_nfs -o vers=4`) includes `hidden`
> in the `createattrs` of every `CREATE` and `OPEN` with `OPEN4_CREATE` once the server lists it, so creating any
> file or directory fails with `NFS4ERR_ATTRNOTSUPP` and the application gets `EIO`. Seen in the request as
> attribute mask `[25 33]` (`hidden`, `mode`).
>
> billy has no place to keep either flag, so this removes both from `supported_attrs` and from the `GETATTR`
> encoder; clients then stop sending them. With the change, creates, writes, renames and removes work from macOS,
> and `go test ./...` passes.

## `rpc-auth.patch`: an `Authorize` hook, and well-formed denied replies

`Server.Authorize`, when set, sees the procedure number and the credential (flavor and opaque body) of every call
that has a handler, before dispatch; a refusal is answered with `MSG_DENIED` / `AUTH_ERROR` (`AUTH_TOOWEAK`).
davdrive uses it to accept only the mounting user's AUTH_SYS uid (and root), because the server listens on a TCP
port every local account can reach. go-nfs logs each refusal at debug level as `Refused <call>: credential not
authorized (flavor <n>)`; the hook knows why it refused and logs the reason itself.

Denials exposed two encoding bugs in every `MSG_DENIED` reply, found with a raw RPC client:

- `writeHeader` writes the internal `ResponseCode` (`ResponseCodeAuthError` = 7) where RFC 5531 puts
  `reject_stat`, whose only values are `RPC_MISMATCH` = 0 and `AUTH_ERROR` = 1. The patch writes `reject_stat`.
- `AuthError.MarshalBinary` and `RPCMismatchError.MarshalBinary` write little-endian, while XDR (RFC 4506) is
  big-endian, so `AUTH_TOOWEAK` (5) arrives as `0x05000000`. The patch encodes both big-endian, like
  `NFSStatusError` already does.

Upstream pull request text:

> **rpc: add Server.Authorize; fix the encoding of denied replies**
>
> A server reachable by more than its intended client has no way to refuse calls by credential: `Handler.Mount`
> covers only NFSv3 MOUNT, and NFSv4 never calls it. `Server.Authorize func(proc, flavor uint32, body []byte) bool`
> is checked in `conn.handle` before the handler runs; a false result answers `MSG_DENIED` / `AUTH_ERROR`
> (`AUTH_TOOWEAK`). Nil keeps today's behaviour.
>
> Denied replies were malformed in two ways. `writeHeader` wrote the `ResponseCode` value (7 for an auth error) as
> `reject_stat`, which RFC 5531 defines as `RPC_MISMATCH` = 0 or `AUTH_ERROR` = 1. And
> `AuthError.MarshalBinary` / `RPCMismatchError.MarshalBinary` used `binary.LittleEndian`, so clients decoded
> `AUTH_TOOWEAK` as `0x05000000` and version ranges byte-swapped. Both are fixed; `go test ./...` passes.

## `accept-retry.patch`: keep serving after running out of file descriptors

`Serve` retries a failed `Accept` only when the error is a timeout, which a listener without a deadline never
returns. Running out of file descriptors (`EMFILE`, `ENFILE`) ends `Serve` instead, so a moment of descriptor
pressure stops the NFS server for good, and davdrive has to unmount and stop. Upstream commit `3e38b0a` ("use the
newer replacement for `Temporary` errors", 2022) swapped the deprecated `net.Error.Temporary()` for `Timeout()`,
which dropped exactly these errors. The patch retries `EMFILE` and `ENFILE` too, with the existing backoff (5 ms,
doubling up to 1 s), as `net/http`'s `Serve` does, and logs each retry at warning level.

Upstream pull request text:

> **server: keep accepting after running out of file descriptors**
>
> Since 3e38b0a replaced `ne.Temporary()` with `ne.Timeout()` in `Serve`, only timeouts are retried. A listener
> without a deadline never times out, and the errors `Temporary()` covered, `EMFILE` and `ENFILE`, now end
> `Serve`: one burst of descriptor pressure shuts the server down for good, while `net/http` waits it out. This
> retries those two errors with the existing backoff and logs each retry, as `net/http` does. With a listener
> whose `Accept` fails with `EMFILE`, `ENFILE`, `EMFILE`, then `net.ErrClosed`, `Serve` used to return the first
> error after one call; it now retries three times and returns `net.ErrClosed`. `go test ./...` passes.

## `create-exists.patch`: refuse CREATE of a name that is taken

`nfs4OnCreate` makes a directory with `MkdirAll`, which succeeds when the directory already exists, so a `CREATE`
of a taken name answered `NFS4_OK`. RFC 7530 (section 16.4) has `CREATE` fail with `NFS4ERR_EXIST` there, and
go-nfs's own NFSv3 `MKDIR` already answers `NFS3ERR_EXIST`. On a Linux mount (Ubuntu 24.04), `mkdir` of a directory
the client had not seen since mounting succeeded instead of failing with `EEXIST`, which breaks every program that
uses `mkdir` as a lock; the macOS client looks the name up first and answered `File exists` with or without the
patch. The patch checks the name with `Lstat` first, as `OPEN` already does for a guarded create.

Upstream pull request text:

> **nfs4: answer NFS4ERR_EXIST to CREATE of an existing name**
>
> `nfs4OnCreate` calls `MkdirAll`, which returns nil for a directory that already exists, so `CREATE` of a taken
> name succeeds. RFC 7530 section 16.4 requires `NFS4ERR_EXIST`, and NFSv3 `MKDIR` (`nfs_onmkdir.go`) already
> returns `NFS3ERR_EXIST` for it. A Linux client sends this `CREATE` for `mkdir(2)` of a name it has not looked up:
> on an Ubuntu 24.04 mount, `mkdir` of a directory created before a remount succeeded, so `mkdir`-based locking
> stops excluding anyone (the macOS client looks the name up first). This checks the name with `Lstat` before
> `MkdirAll`, as `nfs4OnOpen` does for `GUARDED4`. A raw COMPOUND of `PUTROOTFH` and `CREATE` sent twice used
> to answer `NFS4_OK` both times; the second now answers `NFS4ERR_EXIST`. `go test ./...` passes.

## `rename-handles.patch`: move filehandles on rename

`CachingHandler` maps each filehandle to a path. `RENAME` (NFSv3 and NFSv4) invalidated the renamed entry's handle
and left the handles below a renamed directory at the old path, while `GETATTR` advertises `FH4_PERSISTENT`. A
file renamed while open went stale under the program writing it (log rotation), and a handle below a renamed
directory answered `NOENT`, then named whatever was created at the old path next: writes through a descriptor
opened on the old file landed in the new one. The patch adds an optional `HandleRenamer` interface, which
`CachingHandler` implements: after a successful rename it re-points the handles of the entry and of everything
below it at the new path, keeping their UUIDs, and drops those of the entry the rename replaced. A handler without
it keeps today's invalidation.

Upstream pull request text:

> **rename: move path-keyed filehandles instead of discarding them**
>
> `CachingHandler` keys handles by path, and `RENAME` only invalidates the renamed entry's handle. An open file
> that is renamed goes `NFS4ERR_STALE` (`GETATTR` promises `FH4_PERSISTENT`), and handles below a renamed
> directory keep naming the old path: I/O through them answers `NOENT`, and once a file is created at the old path
> they silently refer to it. Through `nfs4OnCompound`: OPEN `d/log`, RENAME `d` to `d.old`, create a new `d/log`,
> WRITE through the first handle, and the data lands in the new `d/log`. This adds an optional
> `HandleRenamer` interface, implemented by `CachingHandler`, that both `RENAME`s call after a successful rename to
> move the handles of the entry and of everything below it, and to drop those of a replaced target. Handlers
> without it keep the old behaviour. New tests cover the cache, NFSv3 through the client, and NFSv4 compounds;
> `go test ./...` passes.

## `rename-locks.patch`: move open and lock state on rename

NFSv4 open and lock state, and the `ByteRangeLocker` table, are keyed by path, and `RENAME` left them at the old
path. After a locked file was renamed a second owner was granted an exclusive lock on it, the holder's `LOCKU`
of the new name answered `NFS4ERR_BAD_STATEID`, and a new file at the old name was locked by the old file's
holder until its lease ran out. The patch adds `RenamePath(from, to)` to `ByteRangeLocker` (implemented by the
in-memory locker) and a matching step in the state manager, both called from `RENAME`: state at the old path and
below it moves to the new path; lock state of a replaced target is dropped, and its opens stay closable by
stateid but no longer answer to the path.

Upstream pull request text:

> **nfs4: move open and lock state when a file is renamed**
>
> Lock stateids and the locker's ranges are keyed by path, and `RENAME` never updates them. With two clients:
> A locks all of `f` and renames it to `g`; B is then granted an exclusive lock on `g`, A's `LOCKU` with `g` as
> the current filehandle answers `NFS4ERR_BAD_STATEID`, and B's lock on a new `f` is `NFS4ERR_DENIED`. This adds
> `ByteRangeLocker.RenamePath(from, to)`, implemented by `memoryLocker`, and `nfs4StateManager.renamePath`; both
> `RENAME`s call them after a successful rename. They move the state of the entry and of everything below it,
> and drop the locks of a replaced target. `RenamePath` is a new interface method, so out-of-tree lockers need
> it. New tests cover the locker, the state manager and the compound above; `go test ./...` passes.

## `setattr-stat-error.patch`: fail SETATTR when the file cannot be statted

`SetFileAttributes.Apply`, behind NFSv3 and NFSv4 `SETATTR`, NFSv4 `OPEN`-create and the NFSv3 creates, returned
nil when `Lstat` failed with anything but not-exist or permission, without changing anything. During a backend
outage a truncate, `chmod` or `touch` answered success and did nothing; a client that truncates and rewrites a
file cached the short size and later found the old tail behind the new bytes. The patch returns the error as
`NFS3ERR_IO`, which NFSv4 answers as `NFS4ERR_IO`.

Upstream pull request text:

> **file: report a failed Lstat in SetFileAttributes.Apply**
>
> `Apply` returns nil when `Lstat` fails with an error other than `ErrNotExist` or `ErrPermission`, so `SETATTR`
> reports success, echoes the requested mask as `attrsset`, and sets nothing. With a filesystem whose `Lstat`
> fails with `EIO`, a `SETATTR` of size 0 on a 10-byte file answered `NFS4_OK` and left 10 bytes. This returns the
> error as `NFSStatusIO`; the new test sees `NFS4ERR_IO` with an empty `attrsset`. `go test ./...` passes.

## `compound-limits.patch`: bound COMPOUND operations, reply size and READ buffers

`nfs4OnCompound` ran as many operations as the client listed and held every result in memory until the reply was
written, and `READ` allocated the client's count (up to 16 MiB) whatever the file's size. One request of a few
hundred bytes, eight `READ`s of 16 MiB, built a 128 MiB reply; a 16 MiB request fits about 500,000 of them,
enough to kill the daemon. The patch refuses a COMPOUND of more than 64 operations before running any, answering
the first one `NFS4ERR_RESOURCE` as knfsd does (it accepts 50 for NFSv4.0); answers `NFS4ERR_RESOURCE` to the
operation whose result would take the results past 32 MiB, and stops there; and sizes a `READ` buffer to what the
file holds past the offset.

Upstream pull request text:

> **nfs4: bound the operations and reply size of a COMPOUND**
>
> The operation count is client-supplied and every result is kept until the reply is written, while `READ`
> allocates `Count` bytes (clamped to `MaxRead`) regardless of file size. A COMPOUND of `PUTROOTFH`, `LOOKUP`
> and eight `READ`s with count `0xffffffff` builds a 128 MiB reply from a 288-byte request. This refuses more
> than 64 operations with `NFS4ERR_RESOURCE` on the first result, as knfsd does; answers `NFS4ERR_RESOURCE` to
> the operation that would take the results past `2*MaxRead` (RFC 7530 section 15.2); and sizes the `READ`
> buffer from a `Stat` of the file. New tests cover each bound and the allocation of a `READ` of a small file;
> `go test ./...` passes.
