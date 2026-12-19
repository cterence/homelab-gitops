# Runbook: immich v4 migration (PG18 → PG19, vchord 1.5.0, trixie)

One-time migration record, kept for the next CNPG migration. Immich v3.4.3 on
`immich-cnpg-cluster-blue` (PG18, tensorchord image, bookworm) was migrated to
v4.0.0 on `immich-cnpg-cluster-green` (PG19, stock CNPG image on trixie,
vchord 1.5.0 as an image-volume extension, pgvector 1.0.0). Blue was left
untouched as rollback; its removal is a separate later PR.

## Validated findings (do not re-litigate)

- pgsty publishes `ghcr.io/pgsty/cnpg/vchord:1.5.0-19` as a CNPG image-volume
  extension. Its `1.5.0-18` build is broken (references the PG19-only
  `heap_datum_check` symbol) — no "PG18 + vchord 1.5.0" intermediate state
  exists. Worth reporting upstream.
- Pin images by digest. Floating tags can be repointed and nodes cache old
  builds under `IfNotPresent`; a digest pin is the only unambiguous reference.
- The dated trixie build `19.0-202612140810-standard-trixie` ships pgvector
  1.0.0. Mixing catalog 1.0.0 with 0.8.7 files blocks future
  `ALTER EXTENSION vector UPDATE` ("no update path") — keep catalog and
  files on the same version.
- vchordrq searches need the session GUC `vchordrq.probes` set (immich sets it
  in its own queries; ad-hoc psql needs `SET vchordrq.probes = 1;`).
- Subquery-shaped `ORDER BY embedding <-> (SELECT ...)` is not indexable on
  either vchord version — test ANN with a constant vector literal.
- On-demand backups default to the deprecated `barmanObjectStore` method and
  fail on plugin-configured clusters: always pass `--method plugin
  --plugin-name barman-cloud.cloudnative-pg.io`.
- `bootstrap` is immutable after cluster creation: a committed cluster
  manifest must match the live spec, recovery source included.
- Default storage class `local-path` is Retain: deleting a PVC orphans the PV;
  delete the PV manually.
- Patching only the generated Application does not stick — the ApplicationSet
  controller re-renders it. Freeze autosync via the appset template +
  app-of-apps (see pv-migrate-procedure.md).

## Procedure (as executed)

0. Freeze autosync fleet-wide: patch the `applications` ApplicationSet
   template and the `app-of-apps` Application with
   `{"spec":{"syncPolicy":{"automated":null}}}`.
1. Scale immich server + machine-learning to 0 (background jobs write to the
   DB even with no users).
2. Fresh on-demand backup of blue (plugin method, see findings).
3. Create green from the fresh backup: `bootstrap.recovery` +
   `externalClusters` pointing at blue's ObjectStore/serverName, initial
   image = the tensorchord PG18 image. Spec mirrors blue's chart-rendered
   spec field-by-field. Verify row counts table-by-table against blue.
4. In-place upgrade green: `imageName` 19 bookworm build +
   `postgresql.extensions` (pgsty vchord 1.5.0-19, digest-pinned). The
   operator runs the major-upgrade Job; apply the emitted
   `update_extensions.sql` as the postgres superuser (peer auth via
   `kubectl exec`).
5. Swap green to the digest-pinned trixie build (same-major rolling restart).
6. Green backup config: own ObjectStore (`s3://cnpg-backups/immich-green`,
   serverName `immich-cnpg-cluster-green`, same S3 creds secret), plugins
   stanza, ScheduledBackup mirroring blue; the immediate backup is the
   post-upgrade baseline. Verify pod shape parity (plugin-barman-cloud
   container appears).
7. Cutover = merge the migration PR + re-enable autosync (reverse the step-0
   patches with `{"prune":true,"selfHeal":true}`). ArgoCD rolls out the v4
   images, green secret refs, `/cache`, and adopts the green resources.
   Verify app-level: server logs show the green DB, OAuth redirect, ML v2
   models download, helmet CSP headers vs the traefik client-auth setup.
8. Hibernate blue once green is verified:
   `kubectl cnpg hibernate on -n immich immich-cnpg-cluster-blue`.
   Blue removal = separate later PR.

## Rollback

- Before cutover: blue is untouched; delete green (Cluster, PVC, and the
  orphaned PV — Retain policy).
- Failed in-place upgrade: see cnpg-major-upgrade-rollback.md.
- After cutover: repoint the DB_* secret refs back to
  `immich-cnpg-cluster-blue-app`, unhibernate blue, roll immich back to the
  v3.4.3 images.
