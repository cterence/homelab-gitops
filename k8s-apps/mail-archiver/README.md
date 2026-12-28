# mail-archiver

[s1t5/mail-archiver](https://github.com/s1t5/mail-archiver) archives IMAP mail
into PostgreSQL and provides a web UI for search and export. This deployment
uses release `2612.1`, pinned by multi-architecture image digest.

- URL: `https://mail-archiver.snow-delta.ts.net` through the Tailscale ingress.
- Authentication: local bootstrap admin only. OIDC, the REST API, and MCP are disabled.
- Sync: every 15 minutes. Gmail bandwidth tracking pauses each account at 2,500 MB/day.
- Database: one PostgreSQL 19 CNPG instance with a 10 GiB volume.

## Required secrets before the first sync

Add only the shared CNPG backup keys to `terraform/secrets/secrets.yaml` with
`sops edit`, then run `terraform apply` from `terraform/secrets/`. Do not put
their values in Helm values.

```text
mail-archiver.cnpg-backup-s3-creds.ACCESS_KEY_ID
mail-archiver.cnpg-backup-s3-creds.ACCESS_SECRET_KEY
```

Copy the two CNPG backup values from an existing namespace's shared
`cnpg-backup-s3-creds` entry. Do not add the app login or encryption key to SOPS.

## Generated app credentials

`Authentication__Username` is the literal `admin` in `values.yaml`; change it
there before the first sync if needed. The password and credential-encryption
key are generated independently by the existing `password` and `alphanumeric`
ClusterGenerators. The encryption-key template base64-encodes 32 alphanumeric
bytes for the app's 256-bit key requirement.

Both ExternalSecrets use `refreshPolicy: CreatedOnce`, `creationPolicy: Orphan`,
and `target.immutable: true`. ArgoCD syncs and ExternalSecret recreation do not
rewrite an existing value. `refreshInterval: "0"` alone is not sufficient because
an ExternalSecret update can still trigger a refresh. Orphan keeps the generated
Secret when its ExternalSecret is deleted.

Do not delete either generated Secret. Restoring a lost encryption key requires
a backup; otherwise every mailbox password must be entered again. Velero includes
both Secrets in the namespace backups.

Retrieve the bootstrap password with this command; it prints plaintext:

```sh
kubectl -n mail-archiver get secret mail-archiver-credentials \
  -o jsonpath='{.data.Authentication__Password}' | base64 -d
```

Sign in at the Tailscale URL with `admin` and the generated password, then change
the bootstrap password when prompted. Reloader restarts the app if either
generated Secret changes.

## Startup

A `wait-for-postgres` initContainer uses `pg_isready` and the pinned
multi-architecture CNPG PostgreSQL 19 image before the app starts. This prevents
the app's automatic EF migrations from racing CNPG bootstrap. If the database
does not become ready, the pod remains in `Init` instead of starting without a
schema.

All three HTTP probes send the `mail-archiver.snow-delta.ts.net` Host header
required by `AllowedHosts`.

## Posteo and Gmail accounts

Add each account under **Email Accounts** with IMAP over TLS on port 993.

- Posteo: host `posteo.de`, full email address and Posteo password.
- Gmail: host `imap.gmail.com`, full email address and a Google app password.
  Enable 2-Step Verification and IMAP first. Hiding `[Gmail]/All Mail` from IMAP
  avoids downloading the same message through every label.

Mailbox credentials are entered in the app, not stored in this repository.

## Data and backups

Parsed messages, attachments, users, and archive metadata live in CNPG.
`RawMessages__Enabled=false`: original byte-for-byte `.eml` files are not kept,
so exported messages are reconstructed. Enabling raw storage needs a new
capacity and backup review.

CNPG barman-cloud writes daily backups and WAL to
`s3://cnpg-backups/mail-archiver` on the main Garage, with 7-day retention.
The Velero volume policy skips CNPG PVCs.

ASP.NET DataProtection keys use the retained 50 MiB PVC
`mail-archiver-data-protection`, mounted at `/app/DataProtection-Keys`.
The namespace is included in both Velero schedules for this key ring and the
app resources. Losing only this PVC invalidates existing sessions; losing the
generated credential-encryption key is more serious because mailbox passwords
cannot be decrypted.
