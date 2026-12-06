# Plan: `davdrive config`, an interactive config wizard

Date: 2026-12-06
Status: APPROVED — implementation authorised by the user on 2026-12-06

## Goal

Add `davdrive config`: a menu of step-by-step questions that creates the config file, adds a mount, edits a
mount and deletes a mount, modelled on `rclone config`. The WebDAV-specific part is URL presets for Infomaniak
kDrive and Nextcloud, plus optional checks of `password_command` and the connection before saving.

## Scope & constraints

Touches:

- `internal/config`: split `Load` into decode and validate steps; add `Encode`, `Canonical`, `Save`; refuse the
  home directory and its ancestors (`/` included) as a mountpoint (task 1b, added by the user on 2026-12-06).
- `internal/server`: export `Check` and `CheckVFS`, both thin wrappers over the existing `newRemote` and
  `vfsOptions`.
- `internal/platform`: `PasswordCommands`, one implementation per OS, plus a shell-quoting helper.
- `main`: new `cmd_config.go` (command, menu, flows, prompt helper), registered in `newRootCmd`.
- `README.md`, `CONTRIBUTING.md` (Layout table), and `Load`'s missing-file message.

Must not change:

- The config schema. No new keys, so a file the wizard writes loads in today's release and the reverse.
- Any AGENTS.md invariant. The wizard never asks for or stores a password; the password still reaches the daemon
  only through the pipe; the `https://` / loopback-`http://` rule is enforced by the same `validateURL`.
- Package edges: `main` → `config`, `platform`, `server`; `server` → `config`, `fsys`; the other three import no
  internal package.
- How `mount`, `unmount`, `status` and `daemon` behave.

Decisions taken with the user on 2026-12-06:

- A save rewrites the file through the TOML encoder, so comments and layout are not kept. The previous file is
  kept as `config.toml.bak`; see the rule in task 3 and the first open question.
- Presets: kDrive, Nextcloud, Other (a full URL).
- Checks offered after a mount's fields are entered: run `password_command`, and test the connection.
- Fields asked: `url`, `user`, `password_command`, `mountpoint`, plus an advanced step for `mount_options`,
  `vfs_write_back` and `vfs_cache_max_size`. Every other `[vfs]` key is kept as it is.

## Menu and flows

```text
Config file: ~/.config/davdrive/config.toml

  1) kdrive   https://123456.connect.kdrive.infomaniak.com   ~/kDrive

e) Edit a mount
n) New mount
d) Delete a mount
q) Quit
e/n/d/q>
```

With no mounts (or no file), only `n` and `q` are offered. Every prompt shows its default in brackets; Enter
keeps it. In edit, `-` clears an optional field. Each completed action (new, edit, delete) is saved straight away
after a confirmation, as `rclone config` does. End of input (Ctrl-D) aborts: the action in progress is
discarded, earlier saves stay, and the command exits 1.

- **New**: provider (1 kDrive, 2 Nextcloud, 3 Other) → URL inputs → name (default `kdrive` / `nextcloud` / `dav`
  if free) → user → `password_command` (only when a user is set) → mountpoint (default `~/<name>`) → advanced
  y/N → check (c: password_command and connection, p: password_command only, s: skip) → summary → save y/N.
- **Edit**: pick a mount (number or name; the only mount is the default) → URL as a plain prompt (no presets) →
  user → `password_command` → mountpoint → advanced y/N → check → summary → save. Nothing changed: "No changes",
  no write.
- **Delete**: pick a mount → refused while it is in use (task 10) → confirm, default No → save. Prints where the
  cache and log stay.

## Tasks

Each task names its files and the check that proves it. They are ordered so each builds on verified ground.

### Task 1 — Split `Load`

Add `Decode(path string, data []byte) (*Config, error)`: TOML syntax and unknown keys only, values left exactly
as written. Add `Parse(path string, data []byte) (*Config, error)`: `Decode` plus today's validation, which
resolves `mountpoint` in its own copy. `Load` becomes read file + `Parse`, and keeps its "does not exist" error.

- Files: `internal/config/config.go`, `internal/config/config_test.go`.
- Verify: existing config tests pass unchanged; a new test shows `Decode` keeps `mountpoint = "~/x"` while
  `Parse` returns `$HOME/x`; `mise run test-short`.

### Task 1b — Refuse the home directory and its ancestors as a mountpoint

Added by the user after approval. `resolveMountpoint` refuses a resolved mountpoint that is `/`, the home
directory, or a directory above it: `mount` would cover the whole home directory (or every home directory). This
covers `mountpoint = "~"`, the home path written out, and `/`. A literal `$HOME` is already refused, because the
config does not expand variables and the result is not absolute. Paths are compared after `filepath.Clean`. When
the home directory cannot be determined, only `/` is refused.

- Files: `internal/config/config.go`, `internal/config/config_test.go`.
- Verify: a table test, written first and seen failing, refuses `~`, `~/`, the home path written out, its parent
  and `/`, and accepts `~/kDrive` and a path beside the home directory (`/tmp/x`).

### Task 2 — `Encode` and `Canonical`

Add `,omitempty` to `user`, `password_command`, `mount_options` and `vfs` (this changes encoding only, not
decoding). `Encode(*Config) ([]byte, error)` uses `toml.NewEncoder` with `Indent = ""`. The v1.6.0 encoder writes
an empty `[mounts]` header before the mount tables; the golden test pins that output. `Canonical(data []byte)
bool` reports `Encode(Decode(data)) == data`, which is true only for a file in the wizard's own layout.

- Files: `internal/config/config.go`, `internal/config/config_test.go`.
- Verify: golden test on the README example with its comments stripped gives exact expected bytes;
  `Decode(Encode(c))` deep-equals `c` for int, string and bool `[vfs]` values; a name with a dot encodes as
  `[mounts."my.drive"]` and decodes back to `my.drive`; an empty config encodes to output `Parse` accepts;
  `Canonical` is false for the README example and true for `Encode`'s own output.

### Task 3 — `Save(path string, cfg *Config, base []byte) ([]byte, error)`

In this order:

- **Validate**: encode `cfg`, then `Parse` the result. If `Parse` fails, return the error; nothing is written.
- **Detect a concurrent change**: read the current file (missing counts as empty). If it differs from `base`,
  return `ErrChanged` ("changed on disk since it was read; run davdrive config again").
- **Back up**: if the current file is non-empty and not `Canonical`, write it to `path + ".bak"` first: beside
  the path as given, not beside a symlink's target, so a dotfiles repository does not collect `.bak` files.
  A `.bak` that is, or leads to, the file the save replaces is refused.
- **Write**: atomically. Resolve symlinks with `filepath.EvalSymlinks` so a link stays a link, then
  `os.CreateTemp` in the target's directory, keep the existing file mode (new files `0600`, new directories
  `0700`), `Sync`, `Close`, `Rename`. The temp file is removed on every error path. The `.bak` is written the
  same way, so a symlink planted at `config.toml.bak` is replaced rather than followed.
  A link to a file that does not exist is refused, not replaced.

It returns the bytes written, which the wizard keeps as its new `base`.

- Files: `internal/config/config.go`, `internal/config/config_test.go`.
- Verify: a new file gets `0600` in a new `0700` directory; an existing `0640` file stays `0640`; a symlinked
  config is still a symlink and its target holds the new bytes; a `base` mismatch returns `ErrChanged` and leaves
  the file unchanged; two mounts on one mountpoint return the `Parse` error with the file unchanged and no temp
  file left; a commented file is copied byte-for-byte to `.bak`; a canonical file writes no `.bak` and leaves an
  existing one untouched; a planted `.bak` symlink is replaced, its target unchanged; a write into a read-only
  directory fails and leaves no temp file.

### Task 4 — `server.Check` and `server.CheckVFS`

`CheckVFS(ctx, map[string]any) error` wraps `vfsOptions`. `Check(ctx, m *config.Mount, password string) error`
runs `vfsOptions(m.VFS)` and then `newRemote`, which already lists the share root. `Check` runs under a timeout
(package var `checkTimeout`, 30 s), because rclone's default connect timeout and low-level retries can stall for
minutes on an unreachable host.

- Files: `internal/server/server.go`, a new `internal/server/check_test.go` using the existing `newDAV` helper.
- Verify: the right password passes; a wrong password returns an error naming the URL; an unknown vfs key and
  `vfs_write_back = "soon"` are rejected; with a handler that never replies and `checkTimeout = 200ms`, `Check`
  returns within 2 s.

### Task 5 — `platform.PasswordCommands(service, account string) (lookup, store string)`

On darwin: `security find-generic-password -s <service> -a <account> -w`, and
`security add-generic-password -U -s <service> -a <account> -w` (`-w` last makes `security` prompt). On linux:
`secret-tool lookup -- service <service> account <account>`, and
`secret-tool store --label=<service> -- service <service> account <account>` (reads the password from its own
prompt; `--` keeps an account starting with `-` from being read as an option). Arguments are shell-quoted by
`shellQuote` in `platform_unix.go`. The wizard prints `store` as advice and
never runs it, so the password never passes through `davdrive`.

- Files: `internal/platform/mount_darwin.go`, `internal/platform/mount_linux.go`,
  `internal/platform/platform_unix.go`, and their tests.
- Verify: `/bin/sh -c "printf %s "+shellQuote(x)` prints `x` exactly for `you@example.com`, `o'brien`, `a b`,
  `$HOME` and `` `id` ``; on each OS, the printed flags match `man security` / `man secret-tool` (checked by hand,
  see open questions); `mise run lint` for both GOOS.

### Task 6 — Prompt helper

In `cmd_config.go`: a `prompter` over a `bufio.Reader` and an `io.Writer`, with `ask(label, def, check)`,
`choose(label, options, def)` and `confirm(label, def)`. Input is trimmed; empty input takes the default; a
failing `check` prints the error and asks again; EOF returns `errAborted`.

- Files: `cmd_config.go`, `cmd_config_test.go`.
- Verify: unit tests for the default on empty input, re-asking after an invalid answer, EOF, and a choice letter
  that is not offered.

### Task 7 — Command and menu

`a.configCmd()` (no args), registered in `newRootCmd`, runs `runConfig(ctx, in, out, path)` with
`cmd.InOrStdin()` and `cmd.OutOrStdout()`. It reads the file (missing is an empty config) and `Parse`s it. If
that fails, it prints `Load`'s error and stops ("fix it by hand"); it never rewrites a file it cannot validate. It
then `Decode`s the raw copy that the flows edit, and runs the menu loop above. After each save it re-parses the
bytes `Save` returned, to refresh the validated copy that the in-use checks read.

- Files: `main.go`, `cmd_config.go`, `cmd_config_test.go`, `helpers_test.go` (an `execute` variant that sets
  stdin).
- Verify: `q` on a missing config writes nothing; an invalid config prints the `Load` error and leaves the bytes
  unchanged; through cobra, `davdrive --config <tmp> config` with scripted stdin reaches the menu, which proves
  `--config` and `DAVDRIVE_CONFIG` are honoured.

### Task 8 — New mount flow

The sequence is in "Menu and flows". Rules for each question:

- kDrive ID matches `^[0-9]+$` → `https://<ID>.connect.kdrive.infomaniak.com`. Hint: the number in the web app's
  URL; with two-factor authentication, use an application password (as the README says).
- Nextcloud: the server address is accepted with or without `https://` and with a subpath
  (`example.com/nextcloud`). Then the user ID, path-escaped, gives `https://<host[/path]>/remote.php/dav/files/<id>/`.
  The hint says the user ID can differ from the login name and that the Files app's settings show the full
  WebDAV address; when unsure, choose Other. `user` defaults to the user ID.
- Other: any URL; `validateURL` (exported) decides.
- Name: `validName` (exported as `ValidName`) and not already used.
- `password_command`: the default is the `lookup` from `PasswordCommands("davdrive-<name>", user)`, with the
  `store` line printed as "store the password first with: …". Empty is allowed (`$DAVDRIVE_PASSWORD` or a prompt
  at mount time).
- Mountpoint: refused when something is mounted there (`isMounted`); if it exists and is not empty, confirm "N
  entries will be hidden while mounted", default No. `ReadDir` runs only after `isMounted` said no, so a dead
  mount cannot hang it. Then the candidate config is encoded and `Parse`d, which catches the home directory and
  its ancestors (task 1b) and overlap with another mount's mountpoint.
- Advanced, `mount_options`: comma-separated. `suid`, `dev` and any `port=` are refused, with the reason from the
  platform comments: they undo the `nosuid`/`nodev` that `platform.Mount` sets, or point the mount at a port
  another local account may hold.
- Advanced, `vfs_write_back` / `vfs_cache_max_size`: shown with the current value or davdrive's default
  (5s / 2G). Each new value is checked alone with `server.CheckVFS(map{key: value})`, so an existing bad key
  elsewhere in `[vfs]` cannot trap the prompt. `-` removes the key.
- Check `c`: `m.Password(ctx)` (reports "using $DAVDRIVE_PASSWORD", "password_command printed one line", or its
  error; never the password or its length), then `server.Check`. Failures are reported and the user picks save,
  edit again, or discard.

- Files: `cmd_config.go`, `cmd_config_test.go`.
- Verify (scripted input, results read back with `config.Load`): kDrive ID `123456` gives the exact URL;
  Nextcloud `https://cloud.example.com/` with user ID `a b` gives `…/remote.php/dav/files/a%20b/`;
  `http://example.com` is asked again and `http://127.0.0.1:8080` accepted; a duplicate name, `~`, an
  overlapping mountpoint, `suid` and `vfs_write_back = soon` are each asked again; the check against an
  in-process WebDAV server passes with the right `password_command` and reports failure with a wrong one.

### Task 9 — Edit flow

Same questions with current values as defaults. Changing a mounted share is allowed, as the README already
documents for a hand edit: the wizard says the change takes effect at the next mount, and for a new mountpoint,
to run `unmount` and then `mount`. When `url` or `user` changes, it prints the README's cache rule: files left
pending under the old remote stay in the old cache directory and upload only if the old values return. Clearing
`user` also clears `password_command`.

- Files: `cmd_config.go`, `cmd_config_test.go`.
- Verify: Enter through every prompt reports "No changes" and leaves the file bytes and mtime unchanged; changing
  `user` saves and prints the cache note; `-` on `mount_options` removes the key; editing a mount marked mounted
  in `fakeMounts` saves and prints the notice.

### Task 10 — Delete flow and the in-use check

`inUse(ctx, m)` uses the validated mount. Any of these counts as in use: `isMounted(Canonical(mp))` is true;
`server.Query` answers; `server.Query` fails with anything except `ErrNotRunning`; the mount table cannot be
read. It does not use `state()`, whose symlink refusal would block deleting a share that can never be mounted.
When in use, delete is refused with the fix: `davdrive unmount <name>`, or `unmount --force` when the server does
not answer. Without that refusal, the share's name would vanish while its server runs, and `unmount <name>`
could no longer find it.

- Files: `cmd_config.go`, `cmd_config_test.go`.
- Verify: deleting one of two mounts leaves the other loadable; deleting the only mount leaves a file `Load`
  accepts with no mounts; a mounted share (`fakeMounts.set`) and a share whose server answers (`serveControl`)
  are refused with the bytes unchanged; a hung control socket (`brokenReply`) is refused with the `--force` fix.

### Task 11 — Docs and messages

In the README's Configure section, a paragraph on `davdrive config`: the menu, presets, checks, the `.bak` rule,
and deletion refused while mounted. The same section states task 1b's rule (not the home directory or above).
The Use table gets a `config` row. The CONTRIBUTING Layout row for
`main.go`, `cmd_*.go` adds `config`. `Load`'s missing-file error becomes "… does not exist; run davdrive config,
or see the README for an example". The two tests that match that text still match its prefix.

- Files: `README.md`, `CONTRIBUTING.md`, `internal/config/config.go`.
- Verify: `markdownlint-cli2 README.md CONTRIBUTING.md AGENTS.md third_party/go-nfs-UPSTREAM.md` and
  `editorconfig-checker` are clean; every README statement is checked against the code from tasks 1–10.

### Task 12 — Gates

Run `mise run all`. Run CONTRIBUTING's smoke test on macOS and in the privileged Ubuntu container, because tasks
4 and 5 touch `internal/server` and `internal/platform` (AGENTS.md requires it for any change there). In a real
terminal on both systems, walk the wizard against the smoke test's `rclone serve webdav` at
`http://127.0.0.1:18080`: new mount with check `c`, both with `password_command` and with no `password_command`
(the prompt path), then edit and delete; then `mount` / `status` / `unmount` the share the wizard wrote.

- Verify: all gates green with zero warnings; the walkthrough output recorded in the pull request.

### Commits

Following CONTRIBUTING, one concern each: `refactor(config): split Load into Decode and Parse` (task 1);
`fix(config): refuse the home directory and its ancestors as a mountpoint` (1b);
`feat(config): encode and save the config` (2, 3); `feat(server): check a mount's connection and vfs options`
(4); `feat(platform): suggest keychain password commands` (5); `feat: add davdrive config wizard` (6–10);
`docs: describe davdrive config` (11). Nothing is committed without your instruction.

## Adversarial hardening

- **complexity**: Looked at what rclone has and what this codebase already has. Cut: rename and copy (the name
  keys the socket, log, lock and cache directory, so a rename is delete plus new, which the docs say); presets in
  edit (a plain URL prompt is enough to change an ID); non-interactive `config add --url …` flags; a TUI library
  (charmbracelet/huh would add a dependency tree for three prompt kinds). rclone's `fs/config` UI was read at
  v1.76.0 (`ui.go`) and rejected: `ReadLine` reads a package-global `os.Stdin`, which tests cannot drive, and
  calls `fs.Fatalf` (process exit) on a read error. Its `EditConfig` menu shape was kept. Reused instead of
  rewritten: `validateURL`, `validName`, `checkMountpoints` (through `Parse`), `vfsOptions`, `newRemote`,
  `Password`. `Save` validates by re-parsing its own output, so validation exists once. Kept after checking: the
  `Decode`/`Parse` split, needed because `validate` overwrites `Mountpoint` with the resolved path, so saving a
  `Load`ed config would replace `~/kDrive` with `/Users/…/kDrive`.
- **review**: Edge cases added to tasks 7–10: missing file, missing parent directory, `--config` naming a
  directory (read error, refused), invalid config (refused, never rewritten), a dot in a name (quoted key),
  Nextcloud address with scheme, trailing slash or subpath, user ID with a space, non-numeric kDrive ID,
  `mountpoint = "~"`, a non-empty mountpoint directory, a dead mount at the mountpoint (`isMounted` before
  `ReadDir`), Enter-through edit (no write), clearing `user`, deleting the last mount, Ctrl-D mid-flow, an
  existing bad `[vfs]` key that must not trap the prompt.
- **security**: The trust boundary is the user's own config file, written as the user. The wizard never reads,
  prints or stores a password; the check uses `Password()`, whose prompt has no echo, and passes the result in
  memory to `newRemote`, which obscures it as it does today. Store commands are printed, never run, so no
  password crosses `davdrive`. Shell-quoting covers user names in suggested commands (task 5). `mount_options`
  refuses `suid`, `dev` and `port=` (task 8). TOML injection is impossible: the encoder quotes values and keys.
  The new file is `0600`; an existing file keeps its mode. The `.bak` and the main file are written by
  temp-and-rename, so a planted symlink is replaced, not followed. Credentials for the check go only to an
  `https://` or loopback URL, which `validateURL` already enforces.
- **errors / leaks**: Every failure path is named: `Save` removes its temp file on any error; `ErrChanged` and
  other save errors leave the in-memory change unsaved, print the error and return to the menu (`ErrChanged`
  tells the user to restart); `Check` is time-limited; `state` errors are not reused for delete (task 10). Leak
  accepted: the webdav backend's HTTP client from `Check` is not closed, so idle connections live until the
  wizard exits.
- **migrations**: Not applicable as a schema migration: there is no schema or data change. Compatibility was
  checked instead: `omitempty` affects encoding only, and a wizard-written file has no new keys, so older and
  newer releases read it alike.
- **concurrency**: The shared state is the config file. Two wizards, or the wizard plus a hand edit, are caught
  by the `base` comparison in `Save` (`ErrChanged`). The remaining window between that comparison and the
  `Rename` is accepted (below). The running daemons were examined: they read the config only at start; delete is
  refused while one runs (task 10). No in-process shared state is added.
- **contract**: Task 1b narrows what `Load` accepts: a mountpoint at the home directory or above stops loading,
  with an error naming it. This is a bug fix (`fix` commit). New subcommand `config`, additive. With the `feat`
  commits, the next release is a minor bump. The `--config` persistent flag applies to it (verified in task 7).
  The new exports in `internal/*` are not public API. Exit codes: 0 on quit, 1 on abort or error, as cobra
  returns `RunE` errors today.
- **arch**: Checked against the edges in AGENTS.md and `docs/audit/arch-profile.md`. The wizard lives in `main`,
  which already imports `config`, `platform` and `server`. The OS-specific text goes to `internal/platform`
  behind build tags: the codebase has no `runtime.GOOS` switches, and this keeps it that way. `server.Check`
  reuses `config.Mount`, an existing edge. No new edge.
- **perf**: Not applicable at scale: a config holds a handful of mounts; `checkMountpoints` is O(n²) on that n;
  the only network I/O is one listing per user-requested check, time-limited.
- **tests**: Each task's verification asserts the outcome: file bytes, `config.Load` results, file modes, symlink
  state, refusal with bytes unchanged. Output text is asserted only where it is the behaviour: notices, refusals
  and the fix they name. Real dependencies are used where they exist: the in-process WebDAV server (`newDAV`,
  `newEnv`), the real filesystem for `Save`, `/bin/sh` for quoting. The fakes are the existing `fakeMounts` and
  `serveControl`. `TestConcurrentWrites` is untouched. The bug fix in task 1b comes with its table test, written
  first and seen failing.
- **config**: `--config`, `$DAVDRIVE_CONFIG` and the XDG default are honoured through the existing
  `a.configPath`; no environment variable is added. Defaults introduced: mountpoint `~/<name>`, service name
  `davdrive-<name>`.
- **privacy**: Examined: the user name (often an e-mail address) is written to the config as today, and also to
  `.bak` (same mode rules). It is shown in the menu on the user's own terminal. No new store or transmission: the
  check sends credentials only to the configured server, which `mount` does anyway.
- **observability**: The wizard prints the saved path, the `.bak` path, each check's outcome, and refusals with a
  `fix:` command in the style of `status`. rclone errors during `Check` go to stderr at rclone's default level. No
  logs are added: it is an interactive command.
- **a11y**: Not applicable as WCAG (no graphical UI). Examined the terminal text instead: no colour, defaults
  printed in brackets, every choice typed as a letter or number, so it works with screen readers and in pipes.
- **i18n**: Not applicable: every davdrive command is English-only, and this one follows them.

## Rollback / abort

Every task leaves the tree building and tested. Tasks 1–5 are library additions that no command uses until
task 7, so stopping after any of them ships nothing visible. The feature is removed by reverting its commits. No
user file needs undoing: a wizard-written config is valid for every release, and the hand-written file it
replaced is kept as `config.toml.bak` (`cp config.toml.bak config.toml` restores it).

## Open questions & accepted risks

- **The `.bak` rule differs from the option text you chose** ("before each save, copy the old file"). Copying
  before every save would overwrite the hand-written original with wizard output from the second save of a
  session onward. The plan copies the file only when it is not in the wizard's own layout, so only when
  something would be lost. Result: `config.toml.bak` always holds the last hand-written version. Say if you want
  the literal rule instead.
- **"Like rsync" was read as `rclone config`**: rsync has no config wizard, and rclone's menu (`e/n/d/r/c/s/q`)
  matches what you described.
- **No rename** (see complexity). Renaming means delete plus new, and the old name's cache directory keeps any
  files still waiting to upload.
- **Nextcloud uses rclone vendor `other`**, like every davdrive mount (`newRemote` hard-codes it). Nextcloud's
  chunked uploads and mtime extension are not used. This is not new; the preset only builds the URL.
- **Not verified yet**: the exact `security add-generic-password` and `secret-tool store` flags. Task 5 checks
  them against each OS's manual page before the strings are fixed.
- **`mount_options` safety applies only in the wizard**: a hand edit can still set `suid`, `dev` or `port=`, as
  today. Tightening `Load` would change existing behaviour and is out of scope.
- **Window between `mount` and its daemon**: `mount` reads the config, then the daemon it spawns reads it again.
  A wizard save in between changes what the daemon serves. Accepted: it needs both commands within milliseconds.
- **Window between the `ErrChanged` check and the rename**: accepted. A hand edit landing inside it is lost, and
  `.bak` cannot recover it. `.bak` is written only when the version read was hand-written, and then holds that
  version, never the lost edit; otherwise it is missing or left from an earlier save, and restoring it would also
  undo the saves made since.
- **Window between the in-use check and the save**: a delete or a mountpoint change is checked against the share's
  mount, control socket and lock just before the save. A server started for the share in between has already read
  the old entry, and one that mounts and is killed between the check's own calls leaves a mount the check did not
  see. Accepted: both need `mount`, or a crash, within milliseconds of the save. Closing them would need the wizard
  to hold the share's lock through the save and the daemon to read its config again under that lock.
- **The check's password prompt reads the terminal directly**, while the wizard reads stdin through a
  `bufio.Reader`. This is safe on a terminal, where each read returns one line. `Password()` prompts only on a
  terminal; with piped input it returns its "no password" error, which the check reports.
- **Home-directory mountpoints, now in scope (task 1b)**: `config.Load` accepted `mountpoint = "~"` and `"/"`
  (`internal/config/config.go:156-191`). The user asked for the fix after approval. A config that used one of
  them stops loading, which is the point. Home paths are compared lexically, so a home reached through a symlink
  and written as its target path is not caught.
