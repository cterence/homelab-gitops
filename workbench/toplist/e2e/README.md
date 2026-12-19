# E2E: match transition performance

`match-transition.mjs` measures the match-screen transition end to end:
timing marks from `web/src/debug.js`, per-request bandwidth via CDP, and
cover-load timing relative to the swap (ghosting detection).

## Run

```sh
# one-time: install the browser
cd e2e && npm install && npx playwright install chromium

# start servers + run the test (installs npm deps on first run)
./e2e/run.sh
```

The script starts the Go server on :8080 and vite on :5173, runs the
test, then kills both. Screenshots land in `e2e/shots/` (gitignored).

## What it needs

- A list with at least 2 songs in `pooling` or `active` status. Use your
  own dev database (configure Jellyfin + a stats source in Settings), or
  seed one:

  ```sh
  rm -f .dev/toplist.db
  sqlite3 .dev/toplist.db < schema.sql
  sqlite3 .dev/toplist.db < e2e/seed.sql
  ```

  The seed creates an active list, a done list, an empty pooling list,
  and a list one match away from completion (for testing the celebration).
  Art and audio will 412 without Jellyfin configured — the test still
  measures timing and API bandwidth.

## Debug marks in the app

`web/src/debug.js` is inactive unless `?debug=1` is in the URL or
`localStorage.toplist_debug = '1'`. When active, the match screen logs
timed marks to the console:

```
[toplist:choose:start] 5048.4ms {side: left}
[toplist:pair:swap] 5265.6ms {}
[toplist:pair:audio-playing] 5448.7ms {}
[toplist:cover:loaded] 5268.5ms {side: left, id: 108}
```

Key marks: `choose:start` → `choose:post-done` (server round trip),
`pair:fade-out-start` → `pair:swap` (fade duration), `pair:swap` →
`pair:audio-playing` (audio start latency), `pair:swap` → `cover:loaded`
(cover cache hit — should be single-digit ms).
