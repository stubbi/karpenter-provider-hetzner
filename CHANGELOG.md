# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed
- A server that `Create` adopted from an earlier attempt for the same NodeClaim was described by this attempt's selection, not by itself. After a restart, a quarantine that began or ended between the attempts, or a NodeClass edit, the NodeClaim (and through registration the Node) could carry another zone, instance type, capacity and allocatable than the server had, and the hash of a spec the server never booted, so NodeClass drift never replaced it. An adopted server is now described by its own server type and location, and new servers record the NodeClass hash and its hashing scheme as the server labels `karpenter.sh/nodeclass-hash` and `karpenter.sh/nodeclass-hash-version`, which adoption reads back. A server adopted without them (created before this release, or under another scheme) gets the hash `unknown`, so NodeClass drift replaces it once; upgrading replaces at most the servers whose launch was in flight. A server whose offering the NodeClass no longer lists is neither adopted nor deleted: the launch fails with `Launched` reason `AdoptedServerNotInNodeClass` and orphan reclaim deletes the server once core has deleted the NodeClaim (#145).
- A launch could fail on capacity while hcloud held a server created for its NodeClaim, so core deleted the NodeClaim and the server ran until orphan reclaim (by default 30 min). This happened when hcloud-go re-sent a create whose response timed out and hcloud refused the copy as out of stock, if hcloud checks stock before the name, and when every offering was quarantined or the NodeClass lost its image before a retry. `Create` now looks for the NodeClaim's server before failing on capacity, an empty selection or a missing image, and adopts it. If the lookup itself fails, the launch is retried rather than failed. A lookup that does not see the server yet (the server list lags behind creates) still fails the launch, and orphan reclaim remains the backstop. The lookup costs one extra list only on those failures (#146).
- `HCloudNodeClass.spec.labels` with a key the provider sets on every server itself (`karpenter.sh/managed-by`, `karpenter.sh/cluster`, `karpenter.sh/nodeclaim`, `karpenter.sh/nodepool`, `karpenter.sh/nodeclass-hash` or `karpenter.sh/nodeclass-hash-version`) made every server of that NodeClass `LabelsDrift` from launch: create overwrote the value, label drift compared it, and each replacement drifted again. The CRD now refuses these keys at admission. Create and label drift ignore them in a NodeClass admitted before that, so such a NodeClass stops replacing its nodes as soon as the controller is upgraded, while every other label in `spec.labels` still drifts as before (#147).
- **This release changes the `HCloudNodeClass` CRD.** Helm does not upgrade CRDs: apply them before `helm upgrade` as the README describes. An existing NodeClass that sets one of these keys stays valid on Kubernetes 1.30 and later, which ratchet CRD validation, but an edit to its `spec.labels` is refused until the key is removed. Removing it replaces no node; the README's [Provider-owned label keys](README.md#provider-owned-label-keys) shows how to find and correct such NodeClasses.
- A server whose create action failed and which hcloud then removed (a placement failure in a location that is out of stock, reported as `resource_unavailable` or `not_found` on the action) was still returned by `Create` since 3.2.0. Its NodeClaim recorded a server that no longer existed and held the pending pods for core's 15-minute registration timeout instead of retrying elsewhere. After a failed action, `Create` now reads the server back; if hcloud has removed it, the launch fails as insufficient capacity for that server type and location, so core quarantines the offering and launches elsewhere at once, and the server's placement-group slot is released as for a create hcloud rejects outright. A server that still exists after a failed action, and every timed-out, cancelled or unpolled wait, is still returned as in #133. These launches now also count in `karpenter_hetzner_server_create_errors_total` (code `other`), next to `karpenter_hetzner_server_create_wait_failures_total{reason="failed"}` (#142).

## [3.2.0] - 2026-12-16

### Fixed
- With the default `placementGroupStrategy: spread`, v3.1.0 could not create placement groups, so a new node pool could not launch any node and a pool with a group from an earlier release could not grow past 10. The provider labelled new groups with `karpenter.hetzner.cloud/placement-group-index`, and Hetzner rejects every label key whose prefix ends in `hetzner.cloud`. The label is now `karpenter.sh/placement-group-index`. There is nothing to migrate: no group could be created with the old key, and groups from before 3.1.0 are still found by name. If you set `placementGroupStrategy: none` to work around this, you can set it back, but the strategy is part of the NodeClass hash, so changing it replaces that NodeClass's nodes (#120).
- A connection to the hcloud API that was dropped without an RST or GOAWAY (by a load balancer or NAT, for example) was reused until the kernel gave up on the socket, so every API call failed and provisioning, drift checks and consolidation stopped for about 15 minutes. The client now sends an HTTP/2 ping after 15 s of silence and closes the connection if the ping goes unanswered for another 15 s, so the next request dials a new one (#123).
- Drift checks no longer make one `GET /servers/{id}` each. Karpenter core re-runs drift detection on every event of any pod on a node, so on a pool with high pod churn (ephemeral CI runners) those requests alone used the whole hcloud project budget and starved server creates, the CCM and CSI volume attaches with `rate_limit_exceeded`. `IsDrifted` now reads servers from one shared list of the cluster's servers, refreshed at most once a minute by a single request that concurrent callers wait for. A failed refresh keeps serving the previous list (never an empty one) for at most 10 min, after which drift checks return the refresh error instead of deciding on old state, and retries back off from 5 s to 5 min, so a 429 does not turn into a request per pod event. A server missing from the list is looked up live once per refresh; concurrent checks of that server share one request, and a failed lookup backs off the same way. Create, delete and liveness reads stay live (#126).
- The failure record of a server ID whose drift lookup failed is now dropped once its retry deadline is 30 min in the past with no new lookup (no drift check asks for the ID any more, e.g. its NodeClaim is gone), so retained records stay bounded by node churn instead of growing with uptime. IDs that are still checked keep their backoff streak (#131).
- The orphan sweep never reclaimed a server whose NodeClaim was gone but which had joined as a Node: any Node with the server's provider ID protected it, so the Node kept core's `karpenter.sh/unregistered` taint forever and the server held its cores and Primary IPs. Only a Node carrying `karpenter.sh/registered` protects its server now, as #53 intended; an unregistered Node is deleted once hcloud accepts the server delete. Several Nodes with one provider ID leave the server alone. Unless a cached registered Node already protects it, a server is checked against one uncached Node list per sweep, and is kept if a live Node with its provider ID is registered, is one of several, or is one the cache has not seen yet (such as a replacement under another name; a later sweep judges it again). The NodeClaim is read again from the API server before the server or Node is deleted, the Node again before its own delete, and the Node delete is conditional on its UID and resourceVersion. A failed server delete leaves the Node; a failed Node delete is retried while hcloud still lists the server as deleting, and after that the cloud controller manager removes the Node once the server is gone (#128).
- A create whose action wait failed after Karpenter core's 5-minute launch timeout leaked its server: `Create` returned an error, so the NodeClaim never got a provider ID and its finalizer had nothing to delete. `Create` now returns the server hcloud accepted even when the wait times out, is cancelled or reports a failed action, so a failed boot surfaces at core's registration timeout instead of as a launch error. These waits no longer count in `karpenter_hetzner_server_create_errors_total`; the new `karpenter_hetzner_server_create_wait_failures_total{reason}` counts them (#133).

### Changed
- Update Karpenter core from v1.14.1 to v1.15.2, with hcloud-go v2.54.0, Kubernetes libraries v0.37.4 and controller-runtime v0.25.3 (#136, #137). With the `NodeRepair` feature gate on, core 1.15 rejects an invalid repair policy set and the controller exits, so the two `Ready` policies now name their action (`ReplaceNode`) and one fallback, and both still skip the drain (`terminationGracePeriod: 0`). Repair itself changed in core: it is now a disruption method, so it respects NodePool disruption budgets (which accept the new `Unhealthy` reason) and skips Nodes annotated `karpenter.sh/do-not-repair`. If the unhealthy node is empty or its pods fit on other nodes, core can delete it without a replacement. When a replacement is needed and `TerminateFirstRepair` is off (the default), core waits for that replacement to initialize before deleting the unhealthy node. See [Node repair without capacity](README.md#node-repair-without-capacity) for the stockout behaviour. `--legacy-node-repair` keeps the 1.14 behaviour. The vendored NodePool and NodeClaim CRDs follow core, and `consolidateAfter` is now optional with a default of `0s`. The chart installs CRDs only on first install, so apply `charts/karpenter-provider-hetzner/crds/` when upgrading.
- Build release images with Go 1.27.5, which fixes GO-2026-6859 and GO-2026-7051 in the shipped standard library, and update `golang.org/x/net` to v0.64.0, which fixes GO-2026-7051 in the module. CI now also builds and runs race and envtest tests with the exact Docker builder toolchain, while keeping the Go 1.26 minimum-version checks. Source builds now require Go >= 1.26.12, which fixes GO-2026-7039, -7049, -7051 and -7052 in the standard library. The pinned vulnerability scan follows the Docker builder version rather than the module minimum.

## [3.1.0] - 2026-10-28

### Added
- `HCloudNodeClass.spec.kubelet` declares the reservations the node's bootstrap applies (`systemReserved`, `kubeReserved`, `evictionHard`), so Karpenter subtracts them when computing allocatable. Previously only a flat 100m/100Mi `kubeReserved` was subtracted whatever the bootstrap reserved, so Karpenter could pick a server the pod did not fit on, leaving it Pending while the empty node was consolidated and replaced. A NodeClass without the field keeps exactly the previous behaviour; one that declares anything is taken at its word, so the flat 100m/100Mi no longer applies to it. Values are validated at admission; the README shows how to read them off a running node on any distribution (#68).
- `karpenter_hetzner_hcloud_ratelimit_{limit,remaining,reset_timestamp_seconds}` gauges mirror the hcloud `RateLimit-*` headers of every request the provider makes, and `karpenter_hetzner_image_cache_total{result}` counts image-resolution cache lookups (#70).
- `HCloudNodeClass.spec.placementGroupIDs` places servers in existing spread placement groups (for example managed in Terraform) instead of provider-managed ones, least-full first. The provider never creates or deletes groups for this list (#69).
- `HCloudNodeClass.spec.kubelet.maxPods` sets the pod capacity Karpenter advertises (default 110, unchanged), so a Talos or k3s `maxPods` setting is visible to the scheduler (#68).
- `HCloudNodeClass.spec.vmMemoryOverheadPercent` removes the share of advertised memory the guest kernel never sees (measured at 4.4-6.9% across sizes) from capacity, so allocatable is no longer overstated by the VM gap. Unset keeps the advertised size, as before: this is opt-in rather than a new default because it shrinks every node's allocatable, which would re-pack existing clusters on upgrade (#68).
- **This release changes the `HCloudNodeClass` CRD.** Helm does not upgrade CRDs: apply them before `helm upgrade` as the README describes, or `spec.kubelet` is dropped by the API server.
- `karpenter_hetzner_server_delete_errors_total{code}` counts failed deletes by hcloud error code (#65).
- At startup the controller checks `HCLOUD_TOKEN` with one authenticated read and exits with a clear error if Hetzner rejects it. Transient failures only log a warning (#65).

### Security
- The release image is built with Go 1.26.10 again (`golang:1.26.10-alpine`, and `go 1.26.10` in go.mod). Dependabot had moved the builder to `golang:1.27.1-alpine` (#75), away from the go.mod toolchain that CI tests with, and both 1.27.1 and 1.26.7 carry standard-library advisories that govulncheck reports as reachable: GO-2026-6809 (crypto/x509) and GO-2026-6603, -6605, -6607, -6608, -6610, -6611, -6612, -6613 and -6617 (net/http, HTTP/2, crypto/tls, net/textproto). All are fixed in 1.26.10. Local builds now require Go >= 1.26.10.

### Fixed
- Servers that hcloud created but whose provider ID was never recorded on the NodeClaim were never reclaimed, so they kept running and billing with nothing pointing at them (#61). This happened whenever a create was interrupted after hcloud accepted it: a failed or cancelled action wait, a rolling update, a leader handover. Create is now idempotent. It adopts this cluster's existing server labelled for the NodeClaim, both before creating and on a `uniqueness_error`. A new orphan controller (on by default; `orphanGC.enabled`, `orphanGC.gracePeriod`, default 30m, minimum 15m) deletes servers that carry a `karpenter.sh/nodeclaim` label, are older than the grace period, whose NodeClaim is gone and that no Node references. New metric `karpenter_hetzner_orphaned_servers_reclaimed_total`. Create makes one extra list call to look for an existing server.
- A node pool on the default `placementGroupStrategy: spread` stopped scaling at 10 nodes, Hetzner's limit for one spread placement group, because the provider reused a single group per node pool unconditionally (#69). It now reads each group's member count, fills the least-full group with room, and rolls over to indexed groups (`karpenter-<cluster>-<nodepool>-1`, `-2`, ...) when all are full. A create that Hetzner refuses with `placement_error` (the group filled between the count and the create) is retried once in another group. The existing un-suffixed group stays index 0, so upgrading keeps using it. The spread guarantee holds only within a group: in a pool larger than 10, nodes in different groups may share a host.
- The provider used far more of the shared, per-project hcloud request budget than it needed (#70). Waiting for a server to boot polled the action every 500ms (the SDK default), about 40 requests per create; it now backs off from 1s to 5s, about 6–8. The placement group is resolved once per node pool and cached instead of listed on every create, which also stops concurrent creates racing to create duplicate groups. Resolved images are cached for 5 minutes (errors are never cached), so a newly uploaded snapshot is picked up within one or two NodeClass resyncs rather than immediately.
- Every provider operation now runs under a context deadline, budgeted by call class rather than uniformly: reads (`Get`, `List`, `IsDrifted`, `GetInstanceTypes`, one nodeclass reconcile) 2m, delete 1m, create submission (preparation, placement group, `servers.Create`) 2m, and the boot wait 10m. controller-runtime imposes no per-reconcile deadline, so previously an operation made of many bounded requests could still hold a worker indefinitely. The boot wait is derived from the caller's context, not the submission budget, so a slow submission can never cancel the wait for a server hcloud already accepted (#71).
- Project quota exhaustion (`resource_limit_exceeded`) no longer quarantines offerings. It used to be treated as a capacity error: every failed create blacklisted the cheapest offering for every NodePool, and the next attempt moved on to the next one, until the whole catalogue was blacked out and events blamed capacity. Quota now shows on the NodeClaim's `Launched` condition with reason `ProjectQuotaExceeded`. Offerings are quarantined only when the error names a server type that cannot be created in a location (#64).
- Create errors that retrying cannot fix are no longer retried as if they were transient. `unauthorized`, `forbidden`, `token_readonly`, `private_net_only_server` and `no_subnet_available` show on `Launched` with a typed reason. `invalid_server_type` quarantines that server type. `uniqueness_error` and `placement_error` are still retried. A delete blocked by delete protection now says how to clear it (#65).

### Changed
- **Drift now compares against the NodeClass's desired state (#63). This is a behaviour change: NodeClass edits that previously only affected new nodes now replace existing ones.**
  - Image drift compares the NodeClaim's launch image with the image the NodeClass currently resolves for its architecture. The previous check compared a server's image with itself and could never fire. It applies only when `imageSelector.version` or `imageSelector.selector` pins the image; a bare selector never drifts on image, so a snapshot upload cannot roll the fleet.
  - New `NodeClassDrift` reason: `userData`, `userDataSecretRef` (the reference, not the Secret's value), `sshKeyIDs`, `placementGroupStrategy` and `enablePublicIPv4`/`enablePublicIPv6` are hashed and recorded on each NodeClaim (`karpenter.hetzner.cloud/nodeclass-hash`). Editing any of them replaces the nodes launched from the previous value.
  - Upgrading does not replace nodes. NodeClaims launched before this release carry no hash and are not treated as drifted; the provider records the current hash on them, so **the first edit to one of those fields after upgrading rolls the nodes**. Plan NodeClass changes accordingly, and use NodePool disruption budgets to pace the replacement.

## [3.0.1] - 2026-10-03

### Fixed
- The release workflow publishes the chart again. `v3.0.0` was tagged and its image was published and signed, but the SBOM step then failed while attaching the SBOM to the GitHub release with the workflow's read-only token, and the chart publish step after it never ran. The step no longer uploads to the release; the SBOM stays a workflow artifact and an in-registry attestation, as in every earlier release. **The 3.0.0 chart was never published. Use 3.0.1**, which is otherwise identical to 3.0.0.

## [3.0.0] - 2026-10-03

### Changed
- **BREAKING** — the image and the OCI chart moved registries. The repository now lives at `github.com/stubbi/karpenter-provider-hetzner`, so releases publish to `ghcr.io/stubbi/karpenter-provider-hetzner` and `oci://ghcr.io/stubbi/charts/karpenter-provider-hetzner`, and the chart's `image.repository` default points there. Releases up to 2.2.0 stay at `ghcr.io/paperclipinc` and nothing newer is published there, so `helm upgrade` has to name the new chart URL. A release that sets `image.repository` itself keeps its own value.
- Every NodePool in the README, `examples/` and the Terraform integration pins `karpenter.sh/capacity-type` to `on-demand`. Karpenter core sets `spot` on every consolidation replacement when a NodePool allows both capacity types. This provider has on-demand offerings only, so such a replacement never launched and the disruption controller retried without end (#88).
- The k3s guide recommends a scoped k3s agent token (`--agent-token`) over the server `node-token`, and documents that `userDataSecretRef` keeps a token out of git and out of the NodeClass but **not off the node** — Hetzner serves userData from the instance metadata service at `169.254.169.254`, readable from inside the server (#51).
- **BREAKING (chart 3.0.0)** — chart resource names and label selectors are scoped to the Helm release. Every object previously carried the hardcoded name `karpenter-provider-hetzner` and every selector matched on `app.kubernetes.io/name` alone, so two releases in one namespace could not coexist: Helm refuses to adopt an object owned by another release, and even past that the two Deployments' selectors each matched both releases' pods, so two ReplicaSet controllers reconciled the same pods against different desired states. The Service, PodDisruptionBudget and ServiceMonitor selectors had the identical omission. Every selector now carries `app.kubernetes.io/instance` (#73).
- **BREAKING (chart 3.0.0)** — `helm upgrade` from 2.x fails until the existing Deployment is deleted, because `.spec.selector` is immutable on `apps/v1`. See the chart README's *Upgrading to chart 3.0.0* for the `--cascade=orphan` procedure that keeps the controller running through the swap (#73).
- **BREAKING (chart 3.0.0)** — the cluster-scoped `ClusterRole` and `ClusterRoleBinding` names now include the release namespace. They are not namespaced, so two releases in *different* namespaces collided on them just as two in one namespace collided on the Deployment. Helm creates the new pair and removes the old one; no manual step (#73).
- **BREAKING (chart 3.0.0)** — `serviceAccount.name` defaults to the release-scoped name instead of `karpenter`. That old default is also what the upstream karpenter chart creates, so the two charts in one namespace silently shared one ServiceAccount and either release's uninstall revoked the other's API access. Set `serviceAccount.name=karpenter` to keep the previous name (#73).

### Fixed
- The chart's `ClusterRole` now grants everything Karpenter core requires. It was missing `pods` `delete`, which core uses to force-delete pods once a node's termination grace period expires. Without it, NodeRepair and NodePool `terminationGracePeriod` tainted the node and then looped forever on `cannot delete resource "pods"`, so a dead node was never removed. Also added: `nodeoverlays` and `capacitybuffers` (for the NodeOverlay and CapacityBuffer feature gates), `podtemplates`, and the `nodeclaims`/`nodepools` finalizer subresources (for clusters running the `OwnerReferencesPermissionEnforcement` admission plugin). This matches the rules in the upstream karpenter chart.
- The hcloud API client now bounds every HTTP request. `hcloud.NewClient` defaults to a bare `&http.Client{}`, which has no `Timeout`, so a connection that is accepted and never answered — a blackholed route to `api.hetzner.cloud`, a middlebox that swallows the response, a stalled TLS handshake — parked the calling goroutine forever. Every caller is a controller-runtime worker and controller-runtime imposes no per-reconcile deadline, so each hung request permanently consumed a worker while the operator kept reporting healthy. The client now carries a 30s per-request timeout plus explicit dial, TLS-handshake and response-header bounds, which also turns a hang into a `net.Error` the SDK's existing retry policy already treats as retryable (#71).
- `Delete` refuses a server that does not carry `karpenter.sh/managed-by=karpenter` and `karpenter.sh/cluster=<clusterName>` — the labels `List` selects on and every server this provider creates has carried since 1.0. The API token can delete any server in the project, and one project commonly holds several clusters plus servers managed by Terraform or by hand, so a provider ID that points at the wrong server (a hand-edited NodeClaim, a restored backup, a second cluster sharing the project) deleted it. The refusal is a plain error, not `NodeClaimNotFound`, so the NodeClaim stays terminating and visible instead of being dropped. (#91)
- The instance-type catalogue refresh no longer holds the cache lock across the hcloud API call. The catalogue is read on every provisioning decision, so a single slow or hung `GET /server_types` stalled every caller — including the overwhelming majority whose cache was warm and who needed no network at all. From the outside that looks like Karpenter having stopped rather than like an API problem. Refreshes are still serialized, by a separate mutex that only refreshers take, so a burst of concurrent misses still makes one API call rather than one per caller (#72).
- `HCloudNodeClass` now validates declared locations against the live hcloud catalogue and requires the referenced network to have a subnet in every location's network zone. Invalid NodeClasses that previously reported `Ready=True` now report `LocationsReady=False`; API failures report `Unknown` (#67).
- A failed catalogue refresh now serves the previously fetched catalogue instead of returning an error. Hetzner's server-type catalogue changes on the order of years, so a six-hour-old copy is not meaningfully less correct than a fresh one — while an error fails `Create` and `GetInstanceTypes` and stops the cluster provisioning at all. A transient 5xx should not be able to do that. The expiry is not extended, so the next call retries the API rather than settling into the stale copy. Offering availability is unaffected either way: it is computed live from the capacity cache on every call, never baked into the catalogue (#72).
- The k3s bootstrap guide and example now render the `karpenter.sh/unregistered=:NoExecute` taint. Karpenter expects a new node to carry it and removes it once core has synced the NodeClaim's labels, taints and owner references onto the Node; the guide never mentioned it. A missing taint does not fail loudly — core logs an error, emits an `UnregisteredTaintMissing` event, and proceeds — so the symptom was pods occasionally landing on a node Karpenter had not finished syncing, which is a race and does not reproduce on demand. The guide also now states which labels the provider already handles, so nobody hand-renders them wrongly (#51).
- Offerings in a location where hcloud has retired the server type are marked unavailable. hcloud keeps pricing a type after retiring it in a location (`cpx11`–`cpx51` in `fsn1`/`nbg1`/`hel1` since 2026-01-01) and refuses every create there with `unsupported location for server type`. Under cheapest-first those offerings were picked first, and each attempt cost a failed create plus a 5-minute unavailable-cache quarantine that expires before the next burst. The per-location deprecation with a past `unavailable_after` is a published date, unlike the `Locations[].Available` stock flag, so it is safe to act on up front. The offerings stay listed, so running nodes of those types are not drifted. (#92)

### Added
- `karpenter_hetzner_server_create_errors_total{code}` counts failed server creates by hcloud error code (`other` when the error carries none). Quota exhaustion (`resource_limit_exceeded`) is mapped to `InsufficientCapacityError` just like a type being out of stock (`resource_unavailable`), so Karpenter routes around both quietly and `server_create_total{result="error"}` cannot tell them apart. A quota alert can now fire on its own. (#94)
- `HCLOUD_API_TIMEOUT` (chart: `hcloud.apiTimeout`, default `30s`, max `5m`) tunes that per-request timeout. It bounds a single HTTP request, not a whole operation: the SDK's action waiter polls `/actions` in a loop of separate requests, so a server create that legitimately takes minutes is many short requests. An unparseable or out-of-range value fails startup rather than silently falling back (#71).
- `karpenter_hetzner_instance_type_cache_total{result="stale"}` counts refreshes that failed and fell back to the previous catalogue. Nothing else surfaces this — serving stale keeps provisioning working, so the only symptom would be a catalogue that quietly stops tracking hcloud (#72).
- The `ubuntu` image family resolves labelled snapshots. It only listed system images, which carry no labels, so `imageSelector.selector` could never match a custom (e.g. Packer-built) Ubuntu snapshot. With a selector set and no matching system image, the newest snapshot matching the selector (and `version`, if set) is used — the same rule the `talos` family already applies. Without a selector, behaviour is unchanged. (#93)
- Chart `nameOverride` and `fullnameOverride`. A release named after the chart — the documented install — keeps every namespaced object name unchanged; `fullnameOverride: karpenter-provider-hetzner` pins the old names for any other release name (#73).
- CI renders the chart. The chart had no CI at all, which is how #73 shipped: `helm lint`, the documented install, every optional resource, and an assertion that two releases in one namespace render neither the same names nor the same selectors. The last one fails against the chart as it stands on `main` (#73).

## [2.2.0] - 2026-09-02

### Changed
- Server type selection now launches the cheapest compatible offering instead of the first type the hcloud API happened to return. Karpenter core already ranks the instance types it sends by price; the provider iterated them in hcloud's own order (ascending server-type id), which puts the pricier CPX family ahead of CX and could buy a type several times the cost of an identically sized alternative. Selection and launch now derive from a single offering, so the location a server is created in — and the `topology.kubernetes.io/zone` label stamped on the node — always match the offering whose price it was ranked on (#50).
- **Check your NodePools before upgrading.** A NodePool that does not constrain `kubernetes.io/arch` may now get arm64 (CAX) nodes wherever an ARM offering prices below the amd64 ones it permits — the old hcloud-id ordering produced amd64 incidentally, not by policy. Pods with amd64-only images and no arch `nodeSelector` fail on such nodes with `exec format error`. Pin `kubernetes.io/arch: [amd64]` on those NodePools to keep the previous behaviour. The architecture remains the pool's choice, not the provider's: Karpenter core decides which instance types are eligible for the pending pods, and the provider launches the cheapest of the ones core sent (#50).

### Fixed
- Offerings whose hcloud pricing carries neither a usable hourly nor a usable monthly net figure are marked unavailable rather than priced at zero. A zero price sorts as the best deal available, so one malformed pricing entry would have won every selection under cheapest-first. They stay listed in the catalogue: karpenter core treats an offering that disappears as drift and would replace every healthy node of that type in that location (#50).
- Instance-type selection is deterministic when several types tie on price. Karpenter core's `OrderByPrice` sorts with an unstable sort and defines no tiebreak, so tied types were ordered arbitrarily and two NodeClaims from one NodePool could land on different shapes; ties now break on type name (#50).
- `Create` no longer dead-ends on an instance type whose architecture the `HCloudNodeClass` has no image for. The image is resolved after the type is chosen, so a miss returned a hard error without demoting the type or marking it unavailable, and Karpenter core requeued the same candidate indefinitely. Candidate types are now filtered against `status.resolvedImages`, which the nodeclass controller already populates per architecture — a single-arch cluster is explicitly supported there, and cheapest-first made that combination reachable by default. When no architecture has an image, the error now names the missing image and architecture instead of reporting `InsufficientCapacityError`, which sent operators to their Hetzner quotas for a problem in the NodeClass (#50).
- Image resolution now distinguishes a catalogue that answers "no such image" from one that could not be read at all. A 429 or 5xx used to clear `status.resolvedImages` and report `ImagesReady=False` — which, now that instance-type selection reads that list, would make Karpenter delete NodeClaims over an API blip. An architecture whose lookup fails transiently keeps its last known good image ID and the condition goes `Unknown`; only a readable catalogue with no match clears an entry. Preserved IDs are dropped as soon as `metadata.generation` moves, so repinning `imageSelector` can never keep launching the previous image. An architecture proven absent is reported and dropped even when a different architecture failed transiently in the same pass, so a deleted image is not hidden behind an unrelated 503 (#50).
- The nodeclass controller verifies an image's architecture before recording it in `status.resolvedImages`. `Create` launches the recorded ID and takes the architecture from the NodeClaim, so an unverified entry boots a node that fails every workload with `exec format error`. The same check now guards `Create`'s live-lookup fallback; the one it previously ran there compared the architecture against itself and could never fire (#50).

### Added
- `karpenter_hetzner_image_resolution_errors_total` counts image lookups that failed without proving the image absent. Those keep the affected architecture on its previously resolved ID and leave the NodeClass `Ready`, so nothing else surfaces them (#50).
- `karpenter_hetzner_instance_type_selection_skipped_total{arch,reason}` counts launches whose instance-type selection had to pass over an architecture — one per architecture per launch, so the rate tracks how often the provider routes around a missing image rather than how many server types Hetzner publishes (#50).

## [2.1.1] - 2026-08-26

### Fixed
- Chart RBAC grants event `create`/`patch` on the `events.k8s.io` API group alongside the legacy core group. The nodeclass controller records events through controller-runtime's `GetEventRecorder`, which writes `events.k8s.io` Events, so the controller logged `events.events.k8s.io is forbidden` on every event it tried to emit. The core `""` group is kept because karpenter core still uses the legacy recorder (#52).

### Security
- Go toolchain bumped to 1.26.7 (from 1.26.5), clearing five stdlib vulnerabilities flagged by govulncheck (GO-2026-6218, GO-2026-6090, GO-2026-6089, GO-2026-5972, GO-2026-5026; all fixed by 1.26.6). The release image builder is pinned to `golang:1.26.7-alpine` so the shipped binary is built with the same toolchain CI tests with. Local builds now require Go >= 1.26.7 (#57).

### Changed
- `make vendor-core-crds` downloads the `sigs.k8s.io/karpenter` module before resolving its directory, fixing `generate` CI failures on any PR that changes `go.mod`/`go.sum` (cold module cache made `go list -m` return an empty dir) (#57).

### Changed (dependencies)
- Bumped `sigs.k8s.io/karpenter` to 1.14.1, `hetznercloud/hcloud-go` to 2.47.0, and `k8s.io/{api,apimachinery,client-go}` to 0.36.4 (#58).

## [2.1.0] - 2026-08-01

### Fixed
- Pods bound to an hcloud CSI volume can now trigger provisioning. The hcloud CSI driver pins `PersistentVolume` `nodeAffinity` on `csi.hetzner.cloud/location`, which Karpenter did not recognize, so volume-topology scheduling rejected every PVC-backed pod with `label "csi.hetzner.cloud/location" does not have known values`. That domain is now aliased to the standard `topology.kubernetes.io/zone` via `NormalizedLabels`, mirroring how `karpenter-provider-aws` aliases `topology.ebs.csi.aws.com/zone`. No NodePool or StorageClass changes are needed (#46).

### Added
- Chart: `nodeSelector`, `affinity`, `tolerations`, `topologySpreadConstraints`, `imagePullSecrets`, `priorityClassName`, `command` and `args` on the controller Deployment. All empty by default, so existing releases render unchanged (#47).
- Chart: optional `podDisruptionBudget` (off by default; `maxUnavailable: 1` when enabled). `minAvailable` and `maxUnavailable` are mutually exclusive positive integers, and configurations that would block all voluntary drains (`minAvailable >= replicas`, `maxUnavailable: 0`) are rejected at render time. `replicas` is likewise validated as a non-negative integer (#47).

## [2.0.0] - 2026-07-28

### Changed
- **BREAKING:** `HCloudNodeClass` graduated from `karpenter.hetzner.cloud/v1alpha1` to `karpenter.hetzner.cloud/v1`. There is no conversion webhook — update `apiVersion` in your manifests and re-apply your node classes (#37).

### Added
- k3s agent bootstrap support: `examples/k3s-nodeclass.yaml` and `docs/k3s-bootstrap.md`.
- Artifact Hub repository ID and badge (#32).

### Fixed
- The chart ships the Karpenter core CRDs (`NodePool`, `NodeClaim`), so a clean install no longer leaves the controller crash-looping on its own watches. Both are vendored from the pinned `sigs.k8s.io/karpenter` during `make generate`, so a dependency bump that changes either schema fails the `generate-verify` CI gate instead of shipping a stale CRD (#44).
- The operator image is pinned to the chart's `appVersion` instead of floating on `:latest`, so an installed chart runs the operator it was published with (#45).
- Return `NodeClaimNotFoundError` when deleting an already-gone server, instead of a hard error (#40).

### Changed (dependencies)
- Bumped `sigs.k8s.io/karpenter`, `hetznercloud/hcloud-go`, and GitHub Actions (#34, #35, #36, #39, #41, #42).
- CI reads the Go version from `go.mod` instead of pinning it.

## [1.0.0] - 2026-06-16

First stable release: a complete CloudProvider implementation with full drift
detection, observability, supply-chain attestations, and adoption docs.

### Added
- Image label selector: `HCloudNodeClass.spec.imageSelector.selector` filters Hetzner images by arbitrary labels, so you can pin the exact image (version plus baked extensions, e.g. a gVisor-Talos snapshot) instead of fuzzy description matching (#23).
- Wrong-arch guard: provisioning is rejected when the resolved image architecture does not match the architecture the NodeClaim requires (#23).
- Placement group creation and assignment: `placementGroupStrategy: spread` now actually creates/assigns a cluster-scoped Hetzner placement group (previously declared but a no-op) (#24).
- Location drift detection: servers whose Hetzner location is no longer in the NodeClass `locations` are flagged as drifted (#24).
- Label drift detection: servers whose labels no longer cover the NodeClass `labels` are flagged as drifted (#26).
- Structured logging across provider operations (server create/delete, image resolution, drift) via the controller-runtime contextual logger (#26).
- `seccompProfile: RuntimeDefault` on the controller pod for PSS `restricted` compliance (#26).
- Prometheus metrics (`karpenter_hetzner_*`: server create/delete results and duration, hcloud API calls, drift detections, instance-type cache hits/misses) plus a Helm `ServiceMonitor` (#29).
- Warning Events from the nodeclass controller on every NotReady path, so `kubectl describe hcloudnodeclass` explains why a class is not Ready (#29).
- Examples (`talos-nodeclass`, `ubuntu-nodeclass`, `nodepool-multiarch`) and Talos/Ubuntu bootstrap guides (#28).

### Security
- Cosign keyless signing of the release image using GitHub OIDC (no long-lived keys).
- SLSA provenance attestation (`mode=max`) attached in-registry via BuildKit.
- In-registry SBOM attestation (CycloneDX) attached via BuildKit.
- Standalone SPDX SBOM uploaded as a workflow artifact via `anchore/sbom-action`.

## [0.3.0] - 2026-06-13

### Added
- `HCloudNodeClass.spec.userDataSecretRef`: reference a Kubernetes Secret for cloud-init user data instead of inlining it in the NodeClass spec (#20).

## [0.2.0] - 2026-06-13

### Changed
- Upgraded to Karpenter v1.13.0 (#18).
- Bumped Helm chart to 0.2.0 (#19).

## [0.1.0] - 2026-06-13

### Added
- Initial `CloudProvider` implementation covering all 8 Karpenter interface methods.
- Instance provider: Hetzner Cloud server CRUD (create, get, delete, list).
- Image family provider: Talos and Ubuntu image resolution.
- Instance type provider with pricing data and caching.
- `HCloudNodeClass` CRD with labels and cluster-scope fix.
- Helm chart for `karpenter-provider-hetzner`.
- Multi-arch Docker image (`linux/amd64`, `linux/arm64`) built via cross-compilation (no emulation).
- GitHub Actions: test, lint, release, and `govulncheck` security workflows.
- CI publishes Helm chart to OCI registry on release.

### Fixed
- Resolve images per-architecture; NodeClass is `Ready` if any arch resolves (#14).
- Grant full Karpenter-core RBAC in Helm chart (#13).
- Treat `unsupported location for server type` as an unavailable offering rather than a hard error (#16).

[Unreleased]: https://github.com/stubbi/karpenter-provider-hetzner/compare/v3.2.0...HEAD
[3.2.0]: https://github.com/stubbi/karpenter-provider-hetzner/compare/v3.1.0...v3.2.0
[3.1.0]: https://github.com/stubbi/karpenter-provider-hetzner/compare/v3.0.1...v3.1.0
[3.0.1]: https://github.com/stubbi/karpenter-provider-hetzner/compare/v3.0.0...v3.0.1
[3.0.0]: https://github.com/stubbi/karpenter-provider-hetzner/compare/v2.2.0...v3.0.0
[2.2.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v2.1.1...v2.2.0
[2.1.1]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v2.1.0...v2.1.1
[2.1.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v2.0.0...v2.1.0
[2.0.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v1.0.0...v2.0.0
[1.0.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v0.3.0...v1.0.0
[0.3.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/paperclipinc/karpenter-provider-hetzner/releases/tag/v0.1.0
