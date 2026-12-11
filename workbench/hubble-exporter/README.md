# hubble-exporter

Collects a deduplicated catalog of network flows from the hubble relay and
logs only novel tuples — the source dataset for authoring egress netpols.
Replaces storing the full flow firehose in loki (~1M events/day) with a few
log lines per day, without losing pair completeness: every distinct
(source, destination, protocol, port, verdict) tuple emits exactly one log
line the first time it is observed.

## Flags

| flag | default | description |
|---|---|---|
| `--server` | `hubble-relay.kube-system.svc.cluster.local:80` | hubble relay address |
| `--valkey` | `hubble-exporter-valkey:6379` | valkey instance holding the seen-record set |
| `--pod-cidr` | `10.244.0.0/16` | pod CIDR, used as the relay-side source filter and to classify destinations |
| `--node-cidr` | `192.168.1.0/24` | node LAN CIDR, used to classify destinations |
| `--state` | `/data/seen.json` | legacy JSON seen-state uploaded into valkey when `--migrate` is set |
| `--migrate` | `false` | run the one-time legacy state upload, then rename the file |

## Output

Two structured log events on stdout (picked up by the otel loki pipeline):

- `pair`: novel source->destination tuple — `src_ns`, `src_pod`, `dst_kind`
  (`pod`/`node`/`world`/`host`/`remote-node`), `dst_ns`, `dst_pod`, `dst_ip`,
  `proto`, `dst_port`, `verdict`
- `dns`: novel (source namespace, query name) with the answer `ips` — the
  FQDN inventory for toFQDN egress policies

The stream is filtered relay-side to pod-sourced flows and reconnected with a
backoff on errors. Novelty is tracked in the valkey deployment that ships with
this app (`<release>-valkey`, mirroring the gitea/paperless-ngx pattern): each
record is a key holding the pair tuple, valued with the first-seen unix
seconds and set with SETNX — a restart dedupes against the full history. A
pre-valkey `seen.json` on the `--state` path is uploaded into valkey once when
started with `--migrate` (then renamed to `seen.json.migrated`; the flag can be
dropped afterwards); the exporter itself is stateless.

## Caveats

- The `--pod-cidr` flag must match the cluster's actual pod CIDR. Invalid
  `--pod-cidr`/`--node-cidr` values (not `<ipv4>/<bits>`) abort at startup with
  exit code 2 instead of silently misclassifying flows.
- DNS records only appear once cilium's DNS proxy selects the source pods
  (observation CNP applied to the measured namespaces).
- If valkey is unavailable, records are treated as novel and logged anyway —
  the catalog never silently drops pairs, at the cost of duplicate log lines
  during outages.
- The valkey PVC is excluded from velero backups (same as gitea/paperless);
  losing it re-emits every known pair once, after which dedupe rebuilds.
