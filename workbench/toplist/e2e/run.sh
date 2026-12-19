#!/usr/bin/env bash
# Start the dev servers, run the match transition e2e, clean up.
# Usage: ./e2e/run.sh
set -e
cd "$(dirname "$0")/.."

mkdir -p .dev e2e/shots

# install e2e dependencies on first run
[ -d e2e/node_modules ] || (cd e2e && npm install --no-audit --no-fund 2>&1 | tail -1)

lsof -ti :8080 | xargs kill -9 2>/dev/null || true
lsof -ti :5173 | xargs kill -9 2>/dev/null || true
sleep 1

go run . --token dev --db .dev/toplist.db > .dev/server.log 2>&1 &
SERVER_PID=$!
(cd web && npm run dev > ../.dev/vite.log 2>&1) &
VITE_PID=$!

for _ in $(seq 1 30); do
  if curl -s http://localhost:8080/health > /dev/null 2>&1 && \
     curl -s http://localhost:5173/ > /dev/null 2>&1; then
    break
  fi
  sleep 1
done

node e2e/match-transition.mjs
RESULT=$?

kill $SERVER_PID $VITE_PID 2>/dev/null || true
lsof -ti :8080 | xargs kill -9 2>/dev/null || true
lsof -ti :5173 | xargs kill -9 2>/dev/null || true

exit $RESULT
