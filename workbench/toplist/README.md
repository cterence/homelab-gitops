# toplist

Rank your favorite songs into a top-N list. A dark PWA serves two half-screen
album covers per match; one side plays from around the middle of the song, you
pick the winner, and an Elo score ranks the pool. The list finishes when the
top N has stopped changing.

## Sources

- **Jellyfin** — streams the audio and serves album art; every pool song must
  resolve to a Jellyfin item.
- **Koito** (default), **Last.fm** or Jellyfin play counts — supply the
  "most listened" chart each list pools from.

Jellyfin login uses Quick Connect: the app shows a code, you approve it in a
Jellyfin client you are already signed in to, and the app stores only the
resulting token. Password login stays as a fallback for servers with Quick
Connect disabled. Koito and Last.fm have no OAuth, so their API keys are pasted
in Settings — they are scoped read tokens, not passwords.

## Configuration

Flags (env override in parentheses):

- `--port` (`PORT`) — HTTP listen port, default `8080`.
- `--db` (`TOPLIST_DB`) — SQLite path, default `/data/toplist.db`.
- `--token` (`TOPLIST_TOKEN`) — required single-user login token. Set via the
  `toplist` k8s Secret (sops key `toplist.toplist.TOPLIST_TOKEN`). The server
  allows 10 failed logins per client per minute; the right token is refused
  while that limit is spent.
- `--jellyfin-url` (`TOPLIST_JELLYFIN_URL`) — Jellyfin base URL. When set it
  wins over the one in Settings and the browser cannot override it, so a
  deployment can pin the server address and leave only the token to the user.
- `--koito-url` (`TOPLIST_KOITO_URL`) — same for Koito.

API keys and the Last.fm account are entered in the app's Settings screen and
stored in the database; the login token and the two server URLs can come from
the environment instead. `GET /api/settings` reports a configured URL as
`locked: true`. `DELETE /api/settings/{key}` clears a stored group
(`jellyfin`, `koito`, `lastfm`); saving settings never clears one.

## API

All endpoints live under `/api/` and authenticate with the `toplist_token`
cookie set by `POST /api/login`.

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/login` | `{token}` → session cookie |
| POST | `/api/logout` | expire the session cookie |
| GET | `/api/me` | 204 while the session is valid |
| GET | `/health` | probe (no auth) |
| GET/POST | `/api/settings` | read stats-source config / save keys |
| DELETE | `/api/settings/{key}` | clear `jellyfin`, `koito` or `lastfm` |
| POST | `/api/jellyfin/quickconnect` | `{url}` → `{code, secret}` device-code login |
| POST | `/api/jellyfin/quickconnect/connect` | `{url, secret}` → 202 until the code is approved, then stores the token |
| POST | `/api/jellyfin/login` | `{url, username, password}` → stores Jellyfin token (fallback when Quick Connect is off) |
| GET | `/api/jellyfin/search?q=` | Jellyfin audio search |
| GET | `/api/lists` | all lists with status and match counts |
| POST | `/api/lists` | `{name, source: koito\|lastfm\|jellyfin, top_n, pool_size}`; `top_n` is clamped to `pool_size` |
| DELETE | `/api/lists/{id}` | drop a list and everything under it |
| GET | `/api/lists/{id}/songs` | pool contents |
| POST | `/api/lists/{id}/songs` | `{jf_id, title?, artist?}` manual add; a title and artist pin the chart entry to that item |
| PUT | `/api/lists/{id}/songs/{sid}` | `{jf_id}` re-point one song at another Jellyfin item |
| DELETE | `/api/lists/{id}/songs/{sid}` | manual remove |
| POST | `/api/lists/{id}/pool` | pull top-played and match to Jellyfin; `{fill: true}` reads further down the chart until the pool reaches `pool_size` |
| GET | `/api/lists/{id}/unmatched` | tracks the last pull could not match |
| DELETE | `/api/lists/{id}/unmatched/{uid}` | dismiss one of them |
| GET | `/api/mappings` | the hand matches every pull replays first, each with the Jellyfin item it points at (`matched_title`, `matched_artist`, `matched_album`, empty when the item no longer resolves) |
| DELETE | `/api/mappings?title=&artist=` | forget one |
| GET | `/api/lists/{id}/match` | next pair; `?avoid=a,b` skips two song ids |
| POST | `/api/lists/{id}/match` | `{left, right, winner}` (winner `0` = tie, else one of the pair) |
| POST | `/api/lists/{id}/undo` | drop last match, replay the rest |
| POST | `/api/lists/{id}/reset` | wipe the matches, keep the pool |
| POST | `/api/lists/{id}/finish` | lock the list |
| GET | `/api/lists/{id}/export.csv` | CSV export |
| GET | `/api/audio/{sid}?start=seconds` | proxied Jellyfin audio from an offset |
| GET | `/api/art/{sid}?w=80` | proxied album art; `w` asks Jellyfin for a thumbnail, no `w` for the original |

Missing ids are 404, a frozen pool or finished list is 409, and an unconnected
Jellyfin or stats source is 412.

## Ranking model

Elo (K=32, start 1500). Pairing is weighted, not filtered: every extra match
halves a song's chance of coming up again, and the opponent is picked with a
rating-proximity weight, so the least-played songs dominate without ever
excluding the rest. Repeat album and artist penalties work the same way. A list
is done after 20 consecutive matches leave the top-N order unchanged, or once
every song has played 6 matches. Recording a match on a finished list is
refused; undo replays all matches from scratch and reopens the list, so it
stays the way back from a mis-tap.

Pool songs carry Jellyfin's track and disc number, so the untitled tracks of an
album stay distinguishable. `/api/lists/{id}/songs` is the only pool read: the
client sorts and numbers the rows, and shows no rank until the first match is
recorded. Re-pointing a song at another Jellyfin item keeps
its rating and matches: that is how a track that only appears in the library
later, or one that a rescan re-created with a new id, rejoins a ranking that
already started. Data lives in one SQLite file, dumped daily by the
`sqlite-dump` chart and snapshotted by Velero.

## Hand matches

A pull reads `pool_size` chart entries and matches what it can; the ones it
cannot are listed under the pool, with a search box to place each by hand.
Placing one pins the chart text to the Jellyfin item (`mappings`, keyed on
title and artist), so `Find` is answered once per track rather than once per
list: the next pull replays the pin before it searches, and a later pick for
the same title overwrites the earlier one. A pin whose item has disappeared is
dropped on the next pull, which then searches again. Picking a new item for a
song that is already pooled only moves the media — that path has no chart text
left to key on, so it does not pin.

When the pool comes up short, the pool section offers to fill it: that pull
reads up to `min(2 * pool_size, 500)` chart entries and stops as soon as the
pool holds `pool_size` songs. It is a remedy, not the default — a plain pull
reports exactly what the chart's top entries could not match.

## Development

`nix develop` at the repo root, then from this directory:

```
cd web && npm ci && npm run build   # build the embedded UI first
go test ./...                       # offline suite
```

The Svelte client has no test runner. Its one rule worth testing — whether to
seek to the mid-song cue or trust the server's offset — sits in
`web/src/playback.js` as a pure function, so a runner can cover it without a
DOM or a player.

`web/dist` is gitignored, so `go test` and `golangci-lint` need that UI build
once; CI does it for you. The Dockerfile rebuilds the UI, so the image never
serves a stale one. The Go binary embeds `web/dist` at build time, so rebuild
the binary after the UI build: a running dev server keeps serving whatever it
embedded when it started.

`make dev` runs the whole app locally: the Go server on :8080 with
`--token dev` and a database in the gitignored `.dev/`, plus vite on :5173
proxying `/api` to it.

### Match transition performance

`e2e/` holds a Playwright harness that measures the match transition:
timing marks, per-request bandwidth, and cover-load timing. See
`e2e/README.md`. Add `?debug=1` to the URL (or set
`localStorage.toplist_debug = '1'`) for console timing marks from
`web/src/debug.js` — inactive and zero-overhead otherwise.

Audio is rate-limited server-side (`passthroughAudio` in `api.go`): a 48KB
burst for fast start, then 48KB/s (~2x the 192kbps stream). This stops the
browser buffer-filling entire songs. Cover art is requested at `?w=600`
with `format=jpg&q=75` — PNG sources can be 10x larger at the same size.

## Schema

`schema.sql` is embedded and replayed at every start. It only holds
`CREATE ... IF NOT EXISTS`, so it states the current shape and a new database
needs no bookkeeping. Changes to objects that already exist are entries in
`migrations` in `store.go`: `openStore` applies the steps above the database's
`PRAGMA user_version` inside one transaction per version and bumps it, so a
step runs exactly once, on the same start that opens the file. No migration job,
no separate tool, no version to hand-edit; a database that predates
`user_version` replays the earlier steps harmlessly and is stamped on the way
through.
