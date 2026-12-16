# catbox

Async file transfer between your machines over
[tailcat](https://github.com/tailscale/tailcat) (Tailscale's data plane
without the control plane). One always-on **stash** in the cluster,
daemonless peers, everything end-to-end encrypted.

## Model

- **stash** (`catbox serve`): one tailcat listener in the cluster.
  Holds sealed files for offline targets (spool, 30-day TTL, 100G cap),
  keeps the member roster, and hands out pending files on pull.
  Sealed files are opaque to it. When a deposit would exceed the cap,
  stale deposit partials (no sender still writing them) are evicted
  oldest-first to make room; parked items are never touched.
- **peers**: one-shot commands, no resident process. `catbox recv`
  pulls parked files; `catbox listen` receives direct sends
  while online (it never pulls); senders try the listener first and
  always fall back to the stash. tailcat allows one tunnel per peer
  key, so concurrent client commands serialize on a local lock and
  run one at a time; the lock is an flock, so a crashed command
  releases it by dying.
- Files are sealed to the recipient's node key: 64 KiB
  XChaCha20-Poly1305 chunks under a per-file key wrapped in a sealed
  box (age's STREAM construction). The stash relays ciphertext only.
  Every stream ends with a final chunk carrying the last-chunk
  marker — possibly an empty one — so a truncated stream never
  decrypts as whole, and the receiver checks the sealed header's
  sender key against the roster entry for the claimed sender.
- One file sent to N peers parks one shared body at the stash: the
  per-recipient sealed header rides the deposit's row in the stash's
  database, so a second target's deposit moves ~117 bytes and each
  copy disappears as its target pulls.
- Membership is admin-controlled. The first member to join an empty
  mesh bootstraps as admin; every join after that must present a
  one-time invite code an admin minted (`catbox invite`, 24h TTL).
  Admins can also remove other members over the wire; the stash
  address alone is no longer a membership capability.

## Storage

All structured state lives in one SQLite database per directory
(`modernc.org/sqlite`, WAL mode, so the stash-side commands can write
while `serve` holds it open):

- **stash data dir** (`--data` / `CATBOX_DATA`): `catbox.db` holds the
  stash identity (`kv` row `identity`), the member roster (`members`),
  minted invites (`invites`), and every parked deposit's metadata
  (`deposits` — the sealed header and sizes as a JSON blob plus query
  columns). The sealed bytes stay files in `spool/`: shared bodies
  (`b-*.body`), headerless blobs (`<id>.blob`), and in-flight deposit
  partials (`.part-b-*`) — they stream, resume at chunk offsets by
  file size, and rename atomically, so a database would only hurt
  them.
- **peer config root** (`~/.config/catbox`): `catbox.db` holds the peer
  identity (`kv` row `identity`), the roster cache (`members`), and
  the resolved stash address (`kv` row `stash-resolved`). The Android
  app reads the same database for its offline member list and name.

Roster writes are single immediate transactions (join admits, checks
the invite, and burns it atomically), so the old in-process roster
mutex and the mtime-polling reload are gone: every message reads the
shared database, and an out-of-band edit (`admin --data`, `remove
--data`) is visible on the next message.

**Transition.** The first run with this version imports the legacy
JSON files (`identity.json`, `roster.json`, `invites.json`,
`stash-resolved.json`, spool sidecars) into the database once, gated
by a `migrated` marker; a corrupt legacy roster or invites file is
quarantined (`.corrupt`) during the import, as boot always did. The
legacy files are left in place, so rolling back to an older build
restores the pre-migration state — anything written after the
import lives only in the database. A later release deletes the JSON
code paths and the files.

## Commands

```
catbox serve  [--data DIR] [--region N] [--max 100G] [--ttl 720h] [--health :8081]
catbox addr
catbox join   <name> <invite-token>   # admitted join ("-" reads the token from stdin)
catbox join   <name> <stash-addr>     # fresh mesh: the bootstrap admin
catbox rename <new-name>
catbox invite
catbox remove <member> --yes | --data DIR <member> --yes
catbox admin  --data DIR <member>
catbox reset --yes
catbox send   <member> <file|-|...> | <member> --text <string>
catbox recv   [--dir DIR] [<id>...]
catbox listen [--dir DIR]
catbox dismiss <id>
catbox status [--json]
catbox version
catbox help
```

- `serve` runs the stash. First boot creates the identity (node key,
  pre-shared key, DERP region baked in) in the data dir — resolved
  from `--data`, else `CATBOX_DATA`, else the host default
  (`~/.config/catbox/stash` on Linux,
  `~/Library/Application Support/catbox/stash` on macOS; separate
  from the peer files in the config root, so the two identities
  never collide); the tailcat address is stable for the life of that
  directory. A corrupt database is quarantined (`catbox.db.corrupt`)
  at boot and serve starts empty, never bricked — members rejoin
  with invites, the first rejoin bootstraps as admin again. Logs
  never contain the address or any key material.
- `addr` prints the stash's tailcat address from its data dir:
  `kubectl -n catbox exec deploy/catbox-main -- catbox addr`. Run inside the
  cluster; the address is a bearer capability, treat it like a
  password. It never creates the identity — only `serve` does.
- `join <name> <token>` registers this machine under a lowercase-slug
  name. The token is the invite from `catbox invite` — a base64 blob
  carrying the one-time code and naming the stash; a bare stash
  address instead is the fresh-mesh form, no code needed, and the
  first member bootstraps as admin. A token of `-` is read from
  stdin, keeping the capability out of the shell history. Run once
  per machine; the identity
  lives in the OS config dir (`~/.config/catbox` or
  `~/Library/Application Support/catbox`). A join that fails after
  creating the identity rolls it back — a half-joined device is
  never locked out of joining again.
- `invite` (admin) mints a one-time join code (24h TTL, single use,
  survives a stash restart) and prints it as one base64 token, ready
  to hand to the joiner. The Android app's join card takes the token
  as a paste.
- `rename <new-name>` changes this member's name in the roster; parked
  files follow the new name, and a taken or invalid name is rejected.
  A re-join (rename, listener registration) also refreshes the
  member's identity key from the wire without proof the joiner holds
  it — harmless: the dial key binds the entry to the device itself,
  and a wrong key only breaks that member's own sealed files.
  Stop `listen` first: renaming re-registers without the
  listener address, which would otherwise go stale.
- `remove <member>` drops another member from the roster, parked
  items and all — admin only, over the wire. Both forms require
  `--yes`: the removal destroys every file parked for the member.
  `remove --data
  [DIR] <member>` is the stash-host form: it removes any member
  without being admin, the cleanup path for a device that reset while
  offline and left a ghost (a bare `remove <member>` also takes the
  stash-host form when `CATBOX_DATA` is set, as in the catbox pod).
  `--data` resolves from the flag, else `CATBOX_DATA`, else the host
  default. Both rewrite the roster and sweep the spool; the running
  stash picks the edit up on its next message.
- `admin <member>` grants admin on the stash host: the bootstrap
  for meshes that predate admins, and the recovery path when the
  last admin reset (an admin-less mesh admits no joins until someone
  runs it). `--data` resolves like `serve`'s, and granting an
  existing admin reports it instead of pretending. The stash-dir
  commands (`admin`, `remove --data`) refuse a directory that is not
  a stash data dir: a peer's config dir holds a roster cache too,
  and editing it would report success while changing nothing.
- `reset --yes` leaves the mesh and wipes this machine's identity: it
  removes its own roster entry (the removal is bound to this device's
  dial key — a device can never reset or remove another member) and
  deletes the local identity and roster cache. When the stash is
  unreachable the reset still completes; clean up the leftover entry
  later with `remove` on the stash.
- `send` seals and ships each named file (one member, one or more
  sources per command): `--text "msg"` ships the trailing args as
  raw text, `-` ships stdin — both arrive as
  `text-<YYYYMMDD-HHMMSS>.txt`,
  named by the sender's clock. Direct to the target's listener when it is
  online — the local roster cache is tried first, so a send to an
  online target works without the stash, which is only dialed for
  unknown targets, stale caches, and deposits (3s dial timeout),
  otherwise deposited at the stash until the target pulls. Direct transfers abort after 30
  seconds of silence; a failed direct attempt is tried once — direct
  is best effort, the send falls back to the stash immediately, and
  the next send resumes from the listener's partial. Stash-path
  transfers abort after two minutes; Ctrl-C aborts instantly.
  Interrupted transfers resume at either end: the receiver keeps its
  received bytes in a content-keyed partial (`.part-<sha12>-<size>` in
  the inbox), and the stash keeps an interrupted deposit's partial
  in its spool — the next attempt, direct, deposit, or pull, continues
  at its 64 KiB chunk boundary instead of starting over. Retried
  deposits are idempotent: when the stash already parks the same
  content for the same target, it answers so and no bytes move. One
  receiver per partial: a pull and a direct receive of the same
  content never interleave — the second declines, and the sender's
  fallback finds the item already parked. The file's
  SHA keys a deterministic per-file secret, so a resumed attempt
  decrypts against the existing partial. Stale partials (1 hour
  untouched) are swept at `recv` startup and hourly by `serve`; a
  SHA mismatch deletes the partial outright, and so does an
  imperative cancel (Ctrl-C, the app's cancel button) — only an
  accidental interruption keeps the partial for the resume. Output
  marks a resume with `resumed from N`. Both receive paths announce
  before the bytes (`<peer> is sending <file> directly (size)` for
  direct, `receiving <file> from <peer> (size)` per pulled file), so
  the CLI log and the app's in-flight row always name the file.
- `recv` pulls held files into the inbox dir (OS
  downloads + `/catbox` by default) — everything, or only the files
  named by id (see `catbox status`) — verifying each file's SHA-256
  and acknowledging so the stash deletes its copy; an unknown id is
  an error (exit 4). `listen` only receives direct sends: it publishes its tailcat
  address in the roster and clears it again on shutdown (Ctrl-C);
  pulling stays an explicit decision.
- `dismiss <id | name>` refuses delivery of one of your own pending
  items: the stash deletes it without the bytes ever transferring.
  A file name works when it is unique among your waiting items;
  an ambiguous or foreign name is refused. `status`
  lists the ids of everything waiting for you.
- `status` asks the stash who's in the mesh: files and bytes waiting
  for you there (each with its id, sender, size, and deposit time),
  and every member
  with `[admin]` and `[you]` markers. The roster comes
  straight from the authority, never from the local cache. `--json`
  emits one machine-readable object (name, waiting items, members)
  for the Android app; a `--json` failure prints
  `{"error":{"exit_code":N,"message":"..."}}` on stderr and exits
  non-zero, so callers parse failures the same way.
- `version` prints one line: the build stamp baked in via `-ldflags
  "-X main.version=…"` (the git short rev in nix builds, the image tag
  in Docker builds, `dev` otherwise), then the build time
  (`-X main.buildTime=…`, unix seconds): the Kaniko build moment
  in Docker builds, the commit timestamp in nix builds, `unknown`
  otherwise. The Android app's About dialog shows this output.
- `help` (or bare `catbox`, or `-h`/`--help`) prints the standard
  urfave/cli help and exits 0; subcommands take their own `--help`.
- Exit codes: 0 success (help and version included), 1 runtime
  failure, 2 invalid usage (unknown command, missing arguments, a
  refused `--yes`), 4 no such pending item, 130 interrupted by
  SIGINT/SIGTERM.
- `CATBOX_PACE=<duration>` (unset in production) sleeps per 64 KiB
  chunk of any sealed transfer: a test seam making transfer duration
  deterministic — the integration suite uses it for its mid-transfer
  kill windows.
- Received files never overwrite: a name collision in the inbox
  becomes `name(1).ext`, `name(2).ext`, and so on.

## Deployment

Deployed as the `catbox` umbrella chart (`k8s-apps/catbox`): a
single-replica Deployment (strategy `Recreate`, so the pod name is
`catbox-main-<hash>`) with one PVC at `/data` (the database, the
spool files — the only irreplaceable state is the identity row in
`catbox.db`), health on
`:38081` at `/healthz`. The health listener also serves Prometheus
gauges at
`/metrics`: `catbox_spool_items`, `catbox_spool_bytes`,
`catbox_spool_cap_bytes`, `catbox_members`. A PodMonitor
(`podMonitor.main` in the chart's values) scrapes them. Image
built in-cluster by Kaniko as
`registry.snow-delta.ts.net/catbox:<tag>`; bump `build.yaml` and the
chart's image tag together, never reusing a tag.

## Android

`android/` is a thin single-screen Compose app around the same
binary: cross-compiled `GOOS=android` as `libcatbox.so`, exec'd as a
child process with `HOME` pointed at the app's private storage (the
identity lives there) and the inbox at the app's external files dir
via `--dir`. The app runs one-shot `status --json` / `send` / `recv` /
`dismiss` and holds a long-lived `listen` child whenever it is
on screen — direct sends are always welcome, every waiting file
carries its own receive action, and the waiting header receives
everything at once; parked files can be refused per file with a
confirming dialog. The send confirmation distinguishes how each
file landed: delivered directly, or deposited at the stash
(mixed counts when a batch splits). The bottom bar's Send picks files, the chat icon
sends typed text (the binary's `--text`), and the clipboard icon
sends whatever the clipboard holds. The overflow menu's Reset leaves the mesh and wipes
the app's identity (the binary's `reset`, confirmation dialog first);
the join card takes the
invite token as a paste (or a bare stash address on a fresh mesh).
The app is a share target (`ACTION_SEND`/`SEND_MULTIPLE`, any type):
shared files open straight in the peer picker, shared text is
staged as a clipboard file.
Its server engine (identity key) never conflicts
with one-shot client execs (dial key). While an own-action transfer
is in flight the app holds a bounded partial wake lock, so screen-off
does not suspend it mid-transfer; a listener receive ends with the
screen, its partial resuming wherever the next attempt picks up.

Build (hermetic, offline gradle, pinned debug keystore dedicated to
catbox) — run from this directory:

    make catbox-apk        # → result.apk, ready for adb install

Iterating on the Kotlin in the devshell:

    nix develop ../..#android
    ./android/build-native.sh   # the catbox binary into jniLibs
    cd android && gradle assembleDebug

## v1 limits

Admins mint invites and remove members; there is no demote, transfer,
or second-admin promotion over the wire — `admin --data DIR` on the
stash covers those. No renames beyond `rename`, one stash. Losing
the stash's data dir means a new identity and re-joining every peer
(invites too: they live in the data dir alongside the roster).

Compatibility notes: the code says `stash`, but on-disk JSON keeps
its deployed field names — `identity.json` still writes
`storer_addr` (never renamed: deployed identities must keep
loading), and invite tokens minted by tag 29 (field `storer`) die
with their 24h TTL; new tokens carry `stash`.
