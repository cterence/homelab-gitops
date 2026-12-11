# home-assistant

Home Assistant on a CloudNativePG cluster (`cnpg-cluster` in `values.yaml`,
PostgreSQL major pinned in values via the `postgresql` ClusterImageCatalog).
CNPG backups go to the garage `cnpg-backups` bucket (see
`terraform/secrets/README.md`).

The one-time migration from the truecharts-managed cluster to the official
cloudnative-pg chart (logical replication, sequence resync) is recorded in
[`docs/runbooks/home-assistant-postgres-migration.md`](../../docs/runbooks/home-assistant-postgres-migration.md).
