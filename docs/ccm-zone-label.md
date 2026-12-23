# hcloud CCM zone label

This provider sets `topology.kubernetes.io/zone` to the Hetzner **location**
(`nbg1`, `fsn1`, `hel1`, ...). Its offerings are keyed on the location, and
karpenter core copies the NodeClaim's zone onto the Node at registration.

By default, hcloud-cloud-controller-manager also writes that label when it
initializes a node, with the legacy **datacenter** name instead (`nbg1-dc3`).
If the CCM writes after registration, the Node's zone no longer matches the
zone Karpenter scheduled for. Two things then break:

- **Consolidation.** Core prices a registered node by looking the Node's zone
  up in its instance type's offerings. `nbg1-dc3` matches no offering, so the
  node is priced at 0, no replacement is ever cheaper, and disruption reports
  `Can't replace with a cheaper node`. `karpenter_nodepools_cost_total` still
  looks correct, because it reads the NodeClaim's labels.
- **Scheduling.** Zonal selectors, affinities and topology spread are
  simulated against `nbg1`, while the scheduler later sees `nbg1-dc3`.

Every location has exactly one datacenter, so the datacenter name carries no
more information than the location.

## Supported setup

Run hcloud-cloud-controller-manager **v1.35.0 or later** with
`HCLOUD_INSTANCES_ZONE_LABEL_ENABLED=false`. The CCM then leaves
`topology.kubernetes.io/zone` alone and the label comes from Karpenter. The
CCM still sets `topology.kubernetes.io/region` to the location. Upstream
recommends this setting for new clusters; see the
[zone-label guide](https://github.com/hetznercloud/hcloud-cloud-controller-manager/blob/v1.35.0/docs/guides/zone-label.md).

Do not change the provider's offerings to datacenter names, or add them next
to the location. Core creates one topology domain per zone value, so a
location listed twice becomes two domains and topology spread skew is
computed across them (#141).

## Keeping the setting

Set it in the configuration your cluster manager renders the CCM from, so
every apply, and every new cluster, gets it.

**hcloud-cloud-controller-manager Helm chart:**

```yaml
env:
  HCLOUD_INSTANCES_ZONE_LABEL_ENABLED:
    value: "false"
```

**[kube-hetzner](https://github.com/kube-hetzner/terraform-hcloud-kube-hetzner):**
the module's default CCM version is older than v1.35.0, so pin one as well.

```hcl
hetzner_ccm_version      = "1.39.3" # any release >= 1.35.0
hetzner_ccm_merge_values = <<-EOT
  env:
    HCLOUD_INSTANCES_ZONE_LABEL_ENABLED:
      value: "false"
EOT
```

**[terraform-hcloud-kubernetes](https://github.com/hcloud-k8s/terraform-hcloud-kubernetes):**

```hcl
hcloud_ccm_helm_values = {
  env = {
    HCLOUD_INSTANCES_ZONE_LABEL_ENABLED = { value = "false" }
  }
}
```

**[hetzner-k3s](https://github.com/vitobotta/hetzner-k3s):** it applies the
upstream manifest from `addons.cloud_controller_manager.manifest_url` and
patches only `--cluster-cidr`, `ROBOT_ENABLED` and the network-attached check.
It has no setting for other CCM environment variables, so set the variable
on the Deployment once the cluster exists. Nodes the CCM initialized before
that, such as the control plane, keep the datacenter label; see
[Existing clusters](#existing-clusters).

```sh
kubectl -n kube-system set env deploy/hcloud-cloud-controller-manager \
  HCLOUD_INSTANCES_ZONE_LABEL_ENABLED=false
```

hetzner-k3s applies the manifest with a client-side `kubectl apply`, which
keeps a variable that is not in the manifest's last-applied configuration,
so later `create` runs leave it in place. It is recorded nowhere else, though:
a new cluster, or a recreated Deployment, starts without it. To make it part
of the configuration, point `manifest_url` at a copy of the manifest that sets
it. With a private network, hetzner-k3s uses `manifest_url` as given; without
one, it removes `-networks` from the URL, so host the copy under the name it
ends up requesting.

Check the running value after any cluster manager apply:

```sh
kubectl -n kube-system get deploy hcloud-cloud-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[0].env}'
```

## Nodes Karpenter does not register

The setting applies to the whole cluster. Control-plane nodes and nodes from
static pools have no NodeClaim, so after the change they join with
`topology.kubernetes.io/region` but **no** zone label.

- A `topologySpreadConstraints` entry on `topology.kubernetes.io/zone` with
  `whenUnsatisfiable: DoNotSchedule` cannot place a pod on a node that lacks
  the label; the scheduler reports `missing required label`. With
  `ScheduleAnyway` the pod can still land there, but the scheduler prefers
  nodes that carry the label.
- A pod that must run on those nodes and also spreads by zone therefore needs
  `ScheduleAnyway`. Do not switch the spread to `topology.kubernetes.io/region`:
  the CCM sets it on every node, but this provider does not put it on its
  offerings, so Karpenter has no region values to plan new nodes against.

## Existing clusters

The CCM only labels a node while it initializes it. Changing the setting
does not relabel nodes already in the cluster, so after the change the
cluster is mixed: existing nodes keep `nbg1-dc3`, new nodes get `nbg1` from
Karpenter, and nodes Karpenter does not register get no zone.

Before changing it, find everything that refers to a zone value:

```sh
kubectl get nodepools -o yaml | grep -n -A4 'topology.kubernetes.io/zone'
kubectl get pods,deploy,statefulsets,daemonsets,jobs,cronjobs -A -o yaml \
  | grep -n -A4 'topology.kubernetes.io/zone\|failure-domain.beta.kubernetes.io/zone'
kubectl get pv -o yaml | grep -n -A4 'topology.kubernetes.io/zone\|failure-domain.beta.kubernetes.io/zone'
```

**NodePools.** A requirement on `topology.kubernetes.io/zone` must use
location values. A datacenter value matches no offering, so a NodePool that
lists only datacenter values can never launch a node.

**Workloads.** A `nodeSelector` or node affinity that names `nbg1-dc3` only
matches the old nodes, and Karpenter cannot launch a node for it. Change the
value to the location before those nodes are replaced. A zone topology spread
counts `nbg1-dc3` and `nbg1` as different zones while the cluster is mixed.

**PersistentVolumes.** hcloud CSI volumes pin
`csi.hetzner.cloud/location` (volumes created with csi-driver v2.0.0 pin
`topology.kubernetes.io/region`), never the zone, so the setting does not
affect them. This provider maps `csi.hetzner.cloud/location` to the zone, so
a pod with a location-pinned volume gets a node in the volume's location. A volume from
another provisioner whose node affinity names `nbg1-dc3` can only be used on
the old nodes, and Kubernetes rejects changes to a PersistentVolume's node
affinity once it is set. Move its data to a new volume before the last old
node in that location goes away.

**Old nodes.** Replace them by deleting their NodeClaims a few at a time.
Karpenter drains each one through its normal termination path, so
PodDisruptionBudgets are respected, and each replacement joins with the
location. Changing the NodePool template instead (for example `expireAfter`)
drifts every node in the pool, not only the old ones. Removing the label from
running nodes in bulk is not a safe default: it changes what running pods,
spread constraints and volumes match at once.

## Checking a cluster

Every registered Karpenter node should carry the zone of its NodeClaim:

```sh
kubectl get nodeclaims -o jsonpath='{range .items[*]}{.metadata.labels.topology\.kubernetes\.io/zone}{" "}{.status.nodeName}{"\n"}{end}' |
while read -r zone node; do
  [ -n "$node" ] || continue
  actual=$(kubectl get node "$node" -o jsonpath='{.metadata.labels.topology\.kubernetes\.io/zone}')
  [ "$actual" = "$zone" ] || echo "$node: NodeClaim $zone, Node ${actual:-<none>}"
done
```

No output means they all match.

## Monitoring

The provider runs the same price lookup Karpenter's consolidation runs, over every registered Karpenter node, every 5 minutes. It only reads; it never changes a label. Nodes Karpenter did not launch are never consolidated, so they are not checked; for those, see [Nodes Karpenter does not register](#nodes-karpenter-does-not-register).

- `karpenter_hetzner_nodes_price_unresolved{reason}` counts nodes Karpenter prices at zero and so never consolidates:
  - `label_missing`: the Node has no zone, capacity-type or instance-type label. Registration copies them from the NodeClaim, so something removed one afterwards.
  - `offering_unresolved`: the zone has no priced offering for the instance type in the NodePool's NodeClass, for example a datacenter zone (`nbg1-dc3`) or a location removed from `spec.locations`.
  - `instance_type_unknown`: the instance type is not in the NodePool's catalogue.
- `karpenter_hetzner_price_health_last_success_timestamp_seconds` is when that scan last completed. A failed scan, such as an hcloud error, leaves both metrics at their last values, so check this one before trusting a zero.

The controller logs up to 10 of the affected nodes per scan with their labels and reason. Example alerts:

```yaml
- alert: KarpenterNodesUnpriced
  expr: sum(karpenter_hetzner_nodes_price_unresolved) > 0
  for: 30m
- alert: KarpenterPriceHealthStale
  expr: time() - max(karpenter_hetzner_price_health_last_success_timestamp_seconds) > 1800
```

Only the leader replica scans. The timestamp reads 0 until a scan completes, including on replicas that are not the leader, so the stale alert takes the `max` across replicas. That also covers a controller that never completes a scan.
