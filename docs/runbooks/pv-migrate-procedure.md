# Runbook: pv-migrate full migration procedure

Step-by-step procedure for moving a PersistentVolume's data to a new PVC on
another node with the pv-migrate wrapper (`workbench/pv-migrate`). Run it when
a stateful workload's storage must move to a different node — node swap, disk
migration, or capacity rebalancing.

## Full migration procedure

```bash
# 1. Disable autosync on the ApplicationSet so generated apps don't self-heal
kubectl patch appset -n argocd applications --type=merge -p \
  '{"spec":{"template":{"spec":{"syncPolicy":{"automated":null}}}}}'

# 2. Disable autosync on the app-of-apps so the ApplicationSet itself doesn't re-sync
kubectl patch application -n argocd app-of-apps --type=merge -p \
  '{"spec":{"syncPolicy":{"automated":null}}}'

# 3. Stop the workload:
#    - Regular app: scale to zero
kubectl scale deploy -n <ns> <app> --replicas=0
#    or for a StatefulSet:
kubectl scale sts -n <ns> <sts> --replicas=0
#    - CNPG cluster: hibernate (cannot scale to zero — webhook rejects instances < 1)
kubectl cnpg hibernate on -n <ns> <cluster>

# 4. For each PVC, note the name and PV name, then delete it
#    (for STS with whenScaled:Delete, scaling down already deleted the PVC)
kubectl get pvc -n <ns>
kubectl delete pvc -n <ns> <pvc-name>

# 5. Recreate the PVC:
#    - Regular app: sync only that resource in ArgoCD
#      (a full app sync would scale the workload back up)
argocd app sync <app> --resource :PersistentVolumeClaim:<pvc-name>
#    - StatefulSet with whenScaled:Delete: create manually with the STS
#      naming convention (<volumeClaimTemplate>-<sts>-<ordinal>), e.g. storage-loki-0
#      (see "StatefulSet PVC creation" below)
#    - CNPG cluster: apply manually WITH owner reference and labels
#      (see "CNPG PVC creation" below)
CLUSTER_UID=$(kubectl get cluster -n <ns> <cluster> -o jsonpath='{.metadata.uid}')
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: <cluster>-<ordinal>
  namespace: <ns>
  ownerReferences:
    - apiVersion: postgresql.cnpg.io/v1
      kind: Cluster
      name: <cluster>
      uid: ${CLUSTER_UID}
      controller: true
  labels:
    app.kubernetes.io/component: database
    app.kubernetes.io/managed-by: cloudnative-pg
    app.kubernetes.io/name: postgresql
    cnpg.io/cluster: <cluster>
    cnpg.io/instanceName: <cluster>-<ordinal>
    cnpg.io/instanceRole: primary
    cnpg.io/pvcRole: PG_DATA
    role: primary
  annotations:
    cnpg.io/nodeSerial: "<ordinal>"
    cnpg.io/operatorVersion: "1.30.0"
    cnpg.io/pvcStatus: ready
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: <size>
  storageClassName: local-path
EOF

# 6. Run the migration
go run . --source-pv <old-pv-name> --dest-pvc <pvc-name> --dest-namespace <ns> \
  --source-node <old-node> --dest-node <new-node>

# 7. Restart the workload:
#    - Regular app: scale back up
kubectl scale deploy -n <ns> <app> --replicas=1
#    - StatefulSet: scale back up (STS finds the existing PVC and uses it)
kubectl scale sts -n <ns> <sts> --replicas=1
#    - CNPG cluster: bring back from hibernation, then verify
kubectl cnpg hibernate off -n <ns> <cluster>
kubectl get cluster -n <ns> <cluster>
kubectl get pods -n <ns> -l cnpg.io/cluster=<cluster>

# 8. Re-enable autosync on the app-of-apps
kubectl patch application -n argocd app-of-apps --type=merge -p \
  '{"spec":{"syncPolicy":{"automated":{"prune":true,"selfHeal":true}}}}'

# 9. Verify, then delete the old PV
kubectl get pv <old-pv-name>  # should be Released
kubectl delete pv <old-pv-name>
```

### StatefulSet PVC creation

StatefulSets with `whenScaled: Delete` destroy PVCs on scale-down, so you
can't scale up to recreate the PVC (the pod would start on an empty volume
before the migration runs). Instead, create the PVC manually with the STS
naming convention: `<volumeClaimTemplate.name>-<sts.name>-<ordinal>`.

```bash
# Find the PVC template name and size
kubectl get sts -n <ns> <sts> -o jsonpath='{.spec.volumeClaimTemplates[0].metadata.name}{"\n"}'
kubectl get sts -n <ns> <sts> -o jsonpath='{.spec.volumeClaimTemplates[0].spec.resources.requests.storage}{"\n"}'

# Create the PVC with the STS naming convention
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: <template-name>-<sts>-<ordinal>  # e.g. storage-loki-0
  namespace: <ns>
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: <size>  # match the template
  storageClassName: local-path
EOF
```

When you scale the STS back up (step 7), the STS controller finds the PVC
already exists and uses it instead of creating a new one. No owner
references needed — the STS controller checks by name only.

### Why CNPG needs the owner reference

CNPG discovers a cluster's PVCs via the Kubernetes owner-reference index
(`pvcOwnerKey`), not by label selectors. A manually-created PVC without an
owner reference pointing to the Cluster CR is invisible to the operator.
CNPG sees zero PVCs, sets the cluster to "unrecoverable", and refuses to
create a new primary because the cluster is already initialized. Adding
the owner reference lets CNPG find the PVC, add it to `status.danglingPVC`,
create a pod reattaching to it, and the cluster goes healthy.

### ArgoCD autosync alert

An alert rule `ArgoCDAppOfAppsAutosyncDisabled` is defined in
`k8s-apps/argocd/values.yaml`. It fires when the `app-of-apps` application
has `autosync_enabled="false"` for more than 8 hours, so a disabled
autosync during migration does not go unnoticed.
