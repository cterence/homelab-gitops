# home-assistant

Home Assistant uses SQLite for its recorder database. Database dumps are
configured under `dump` in `values.yaml`.

The earlier migration from the truecharts-managed CloudNativePG cluster to the
official cloudnative-pg chart is recorded in
[`docs/runbooks/home-assistant-postgres-migration.md`](../../docs/runbooks/home-assistant-postgres-migration.md).
