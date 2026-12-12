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

## Configuration

Flags (env override in parentheses):

- `--port` (`PORT`) — HTTP listen port, default `8080`.
- `--db` (`TOPLIST_DB`) — SQLite path, default `/data/toplist.db`.
- `--token` (`TOPLIST_TOKEN`) — required single-user login token. Set via the
  `toplist` k8s Secret (sops key `toplist.toplist.TOPLIST_TOKEN`).

Jellyfin credentials, the Koito URL/API key and the Last.fm user/API key are
entered in the app's Settings screen and stored in the database; only the
login token comes from the environment.

## API

All endpoints live under `/api/` and authenticate with the `toplist_token`
cookie set by `POST /api/login`.

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/login` | `{token}` → session cookie |
| GET | `/health` | probe (no auth) |
| GET/POST | `/api/settings` | read stats-source config / save keys |
| POST | `/api/jellyfin/login` | `{url, username, password}` → stores Jellyfin token |
| GET | `/api/jellyfin/search?q=` | Jellyfin audio search |
| GET | `/api/lists` | all lists with status and match counts |
| POST | `/api/lists` | `{name, source: koito\|lastfm\|jellyfin, top_n, pool_size}` |
| DELETE | `/api/lists/{id}` | drop a list |
| GET | `/api/lists/{id}/songs` | pool contents |
| POST | `/api/lists/{id}/songs` | `{jf_id}` manual add |
| DELETE | `/api/lists/{id}/songs/{sid}` | manual remove |
| POST | `/api/lists/{id}/pool` | pull top-played and match to Jellyfin |
| GET | `/api/lists/{id}/match` | next pair; `?pin=` keeps the last winner, `?avoid=a,b` |
| POST | `/api/lists/{id}/match` | `{left, right, winner}` (winner `0` = tie) |
| POST | `/api/lists/{id}/undo` | drop last match, replay the rest |
| POST | `/api/lists/{id}/finish` | lock the list |
| GET | `/api/lists/{id}/ranking` | songs ordered by rating |
| GET | `/api/lists/{id}/export.csv` | CSV export |
| GET | `/api/audio/{sid}?start=seconds` | proxied Jellyfin audio from an offset |
| GET | `/api/art/{sid}` | proxied album art |

## Ranking model

Elo (K=32, start 1500) with least-played pairing bias and rating-proximate
opponents. A list is done after 20 consecutive matches leave the top-N order
unchanged. Undo replays all matches from scratch. Data lives in one SQLite
file, dumped daily by the `sqlite-dump` chart and snapshotted by Velero.

## Development

`nix develop` at the repo root, then from this directory:

```
go test ./...                 # offline suite
cd web && npm ci && npm run build   # rebuild the embedded UI (commit dist)
```

The committed `web/dist` keeps `go test` working without node; the Dockerfile
rebuilds it so the image never serves stale UI.
