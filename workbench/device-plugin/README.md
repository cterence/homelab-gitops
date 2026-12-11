# device-plugin

Exposes host character devices (GPU render nodes, USB serial adapters) as
extended resources so pods can request them without `privileged`.

## How it works

For each configured device the binary registers a gRPC device plugin with the
kubelet (`/var/lib/kubelet/device-plugins`). A pod that requests the resource
gets the device node mounted into the container and allowlisted in its devices
cgroup — the piece plain hostPath mounts are missing on containerd.

One process serves every configured device, so one DaemonSet covers nodes with
different hardware. A device a node does not have is still registered, but
advertised `Unhealthy`: kubelet reports the slots as unallocatable, which keeps
consumers off that node without the plugin pod failing to start.

Kubelet deletes the plugin sockets when it restarts, and a plugin that does not
register again leaves its resource at capacity `0` on that node: new pods stay
`Insufficient <resource>`, and pods already using the device are killed with
`UnexpectedAdmissionError`. The binary therefore watches its own socket and
re-registers when it disappears, which also recovers the device after a kubelet
restart or upgrade.

## Commands

- `device-plugin` (default) — serve the configured devices until `SIGINT` or
  `SIGTERM`.
- `device-plugin probe` — exit non-zero unless every configured device answers
  on its socket. Used as the DaemonSet liveness probe, so a plugin that stays
  unregistered is restarted.

## Configuration

`--config` (default `config.yaml`) reads both commands:

```yaml
devices:
  - resource: homelab.io/render
    path: /dev/dri/renderD128
    count: 16
  - resource: homelab.io/conbee
    path: /dev/ttyACM0
```

- `resource`: extended resource name, must be `<domain>/<name>` with a
  lowercase domain (kubelet requires DNS-1123; uppercase registers never
  succeed).
- `path`: absolute host path of the device node, injected into consumer
  containers as-is. Plugins register only what the config lists; a path that is
  missing on a node yields `Unhealthy` slots rather than an error.
- `count`: number of slots advertised (default `1`, exclusive). Only use `>1`
  for shareable device nodes such as GPU render devices; each slot is a
  separate allocation to a pod, all mapped to the same node.

Flags: `--debug` for debug logging, `--host-prefix` for the mount point the
health check stats device nodes under. The plugin pod cannot see host device
nodes at their own paths unless they are mounted there, so the DaemonSet mounts
the host `/dev` read-only at `/host/dev` and runs with `--host-prefix /host`.
The path injected by `Allocate` is unaffected.

## Consuming a device

```yaml
resources:
  requests:
    homelab.io/render: 1
```

## Deployment

`k8s-apps/device-plugin` runs one DaemonSet on every node, with
`/var/lib/kubelet/device-plugins` and the host `/dev` mounted read-only at
`/host/dev`. Never mount the host `/dev` at `/dev`: it shadows runc's own. The
config and `--host-prefix` live in the chart's values; editing the ConfigMap
rolls the DaemonSet via Reloader annotations.

There is no per-device DaemonSet and no node pinning. `homelab.io/conbee` is
healthy only on the node with the USB stick and unallocatable elsewhere, which
is enough to keep its consumers on that node.
