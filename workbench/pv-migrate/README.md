# pv-migrate

A CLI wrapper over [pv-migrate](https://github.com/utkuozdemir/pv-migrate)
that migrates data from a Released PersistentVolume to a destination PVC.
It creates a temporary PVC that statically binds the source PV, runs
pv-migrate to copy the data, then cleans up the temporary PVC — leaving
the source PV intact (under a Retain reclaim policy) and the destination
PVC populated.

Designed for migrating local-path PVs between nodes in a homelab cluster.

## How it works

1. **Validate** — Reads the source PV, checks it is Released or Available
   (not Bound to a live PVC), and guards against Delete reclaim policies
   unless `--allow-delete-reclaim` is passed.
2. **Clear claimRef** — Patches the PV's `spec.claimRef` to nil so it
   transitions to Available.
3. **Create temp PVC** — Creates a PVC named `pvmig-src-<pv>` with
   `volumeName` set to the source PV, forcing static binding.
4. **Wait for bind** — Polls until the temp PVC is Bound.
5. **Migrate** — Execs the `pv-migrate` CLI, passing the temp PVC as
   source and the destination PVC as dest.
6. **Cleanup** — Deletes the temp PVC. The source PV returns to
   Released (under Retain). Also runs `pv-migrate cleanup --all --force`
   to sweep any Helm releases left behind by an interrupted migration.

Cleanup runs via `defer` with a fresh context, so it fires on success,
failure, or SIGINT.

## Prerequisites

- The `pv-migrate` CLI must be on PATH.
- A kubeconfig (explicit `--kubeconfig`, in-cluster, or `~/.kube/config`).
- The destination PVC must already exist and be in `Pending` state
  (WaitForFirstConsumer) or already bound to a PV on the target node.

## Usage

```bash
# Dry run: show the plan, create nothing
go run . --source-pv pvc-abc123 --dest-pvc my-pvc --dest-namespace my-ns --dry-run

# Same-node migration (both PVs on the same node, default strategies)
go run . --source-pv pvc-abc123 --dest-pvc my-pvc --dest-namespace my-ns

# Cross-node migration (source PV on homelab2, dest PVC on homelab3)
go run . --source-pv pvc-abc123 --dest-pvc my-pvc --dest-namespace my-ns \
  --source-node homelab2 --dest-node homelab3
```

### Flags

| Flag                        | Description                                                                   |
|-----------------------------|-------------------------------------------------------------------------------|
| `--source-pv`               | Name of the source PersistentVolume (required)                                |
| `--dest-pvc`                | Name of the destination PVC (required, must exist)                            |
| `--dest-namespace`          | Namespace of the destination PVC (required)                                   |
| `--temp-namespace`          | Namespace for the temp PVC (default: source PV's old claimRef namespace)      |
| `--kubeconfig`              | Path to kubeconfig (default: in-cluster or ~/.kube/config)                    |
| `--source-node`             | Pin the source-side pod (sshd) to this node via nodeSelector                  |
| `--dest-node`               | Pin the dest-side pod (rsync) to this node via nodeSelector                   |
| `--strategies`              | Comma-separated pv-migrate strategies (no default in this tool)               |
| `--allow-delete-reclaim`    | Allow migrating from a PV with Delete reclaim policy                          |
| `--allow-dest-mismatch`     | Skip the check that dest PVC name matches source PV's previous consumer       |
| `--delete-extraneous-files` | Pass --dest-delete-extraneous-files to pv-migrate (rsync --delete)            |
| `--ignore-mounted`          | Do not fail if the source or destination PVC is mounted                       |
| `--non-root`                | Run migration containers as non-root                                          |
| `--no-chown`                | Omit chown during rsync                                                       |
| `--source-mount-read-write` | Mount the source PVC read-write during migration                              |
| `--no-compress`             | Disable rsync compression                                                     |
| `--helm-timeout`            | Helm install/uninstall timeout (e.g. 2m)                                      |
| `--log-level`               | pv-migrate log level: DEBUG, INFO, WARN, ERROR                                |
| `--bind-timeout`            | How long to wait for the temp PVC to bind (default 5m)                        |
| `--dry-run`                 | Print the plan and exit without creating anything                             |

### Node scheduling

The `--source-node` and `--dest-node` flags use `nodeSelector` (not
`nodeName`) so the Kubernetes scheduler processes the pods. This is
critical for `WaitForFirstConsumer` PVCs — `nodeName` bypasses the
scheduler, which prevents the VolumeBinding plugin from binding the PVC.

When both flags are set and differ, the `mount` strategy is automatically
stripped (it uses a single pod that cannot mount PVs on two different
nodes). The clusterip and loadbalancer strategies use separate pods
(sshd on the source node, rsync on the dest node) connected over a
ClusterIP service.

### Safety checks

- **PV phase** — Refuses if the PV is Bound to a live PVC (delete the PVC
  first so the PV becomes Released). Refuses if the PV is in the Failed
  phase.
- **Reclaim policy** — Refuses if the PV has a Delete reclaim policy
  unless `--allow-delete-reclaim` is passed, because deleting the temp
  PVC would delete the PV and its data.
- **Dest name match** — Checks that the dest PVC name matches the source
  PV's previous consumer (`claimRef.name`). This catches accidental
  mismatches when copying flag values between runs. Bypass with
  `--allow-dest-mismatch`.

## Full migration procedure

Full migration procedure: see [docs/runbooks/pv-migrate-procedure.md](../../docs/runbooks/pv-migrate-procedure.md).
