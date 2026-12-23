// Package pricehealth reports Karpenter-owned nodes that Karpenter cannot price.
//
// Karpenter prices a running node by looking its zone and capacity-type labels up
// against the offerings of its instance type. A miss prices the node at zero, and
// nothing is cheaper than zero, so consolidation never replaces it and logs
// "Can't replace with a cheaper node", which reads like a considered decision.
// karpenter_nodepools_cost_total keeps reporting correctly throughout, because it
// reads the NodeClaim's labels rather than the Node's, so the failure is silent.
//
// The usual cause on this provider is a datacenter-valued zone label written by
// hcloud-cloud-controller-manager (docs/ccm-zone-label.md). This controller runs core's own lookup over every
// registered node and counts the misses by reason, so the failure shows up as a
// metric. It only reads: it never changes a label or a node.
package pricehealth

import (
	"context"
	"fmt"
	"time"

	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	corev1 "k8s.io/api/core/v1"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
	disruptionutils "sigs.k8s.io/karpenter/pkg/utils/disruption"
	nodepoolutils "sigs.k8s.io/karpenter/pkg/utils/nodepool"

	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/metrics"
)

const (
	// interval is how often nodes are checked. The condition persists until someone
	// fixes it, so there is no value in checking often.
	interval = 5 * time.Minute

	// scanTimeout bounds one scan. Catalogue reads go through the instance-type
	// cache, so a scan normally takes milliseconds; the bound keeps a stuck hcloud
	// call from holding the controller, and a scan that hits it counts as failed.
	scanTimeout = time.Minute

	// maxLoggedNodes caps how many unpriced nodes one log line names. A
	// cluster-wide cause such as the CCM's default zone label hits every node at
	// once, and a fleet-sized line gets truncated or dropped by log pipelines. The
	// metric stays exact; the log is a sample that rotates between scans.
	maxLoggedNodes = 10
)

// Reasons a node does not price, as reported in the metric and the log.
const (
	// reasonLabelMissing: the Node has no zone, capacity-type or instance-type
	// label. Registration copies them from the NodeClaim, so something removed
	// one afterwards.
	reasonLabelMissing = "label_missing"
	// reasonInstanceTypeUnknown: the NodePool's catalogue has no such instance type.
	reasonInstanceTypeUnknown = "instance_type_unknown"
	// reasonOfferingUnresolved: the instance type has no offering for the node's
	// zone and capacity type, or that offering is priced at zero. A datacenter
	// zone (nbg1-dc3), or a location removed from the NodeClass, ends up here.
	reasonOfferingUnresolved = "offering_unresolved"
)

// reasons lists every reason, so each one is published on every scan, including
// at zero.
var reasons = []string{reasonLabelMissing, reasonInstanceTypeUnknown, reasonOfferingUnresolved}

// Controller counts registered Karpenter nodes whose price does not resolve.
// Nodes Karpenter did not launch are never consolidation candidates, so their
// labels cannot disable consolidation and they are not scanned.
type Controller struct {
	kubeClient    client.Client
	cloudProvider karpcp.CloudProvider
	now           func() time.Time
	scans         int
}

// NewController returns a price health controller. cloudProvider must be the one
// core's disruption controller uses (with the NodeOverlay decorator), so this
// controller prices against the same catalogue.
func NewController(kubeClient client.Client, cloudProvider karpcp.CloudProvider, now func() time.Time) *Controller {
	return &Controller{kubeClient: kubeClient, cloudProvider: cloudProvider, now: now}
}

// Name is the controller name.
func (c *Controller) Name() string { return "pricehealth" }

// unpricedNode is one node Karpenter cannot price, with the labels that explain
// why. The fields are exported with JSON tags because the logger encodes values
// by reflection; unexported fields would render as {}.
type unpricedNode struct {
	Node         string `json:"node"`
	Reason       string `json:"reason"`
	InstanceType string `json:"instanceType"`
	Zone         string `json:"zone"`
	CapacityType string `json:"capacityType"`
}

// Reconcile runs one scan. A failed scan leaves the unresolved gauge and the
// last-success timestamp as they were: zeroing the gauge would report a fleet
// nobody looked at as healthy, and the stale timestamp is what says so.
func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	log := logf.FromContext(ctx).WithName(c.Name())
	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	unresolved, err := c.scan(scanCtx)
	if err != nil {
		log.Error(err, "checking whether nodes can be priced")
		return reconciler.Result{RequeueAfter: interval}, nil
	}
	byReason := make(map[string]int, len(reasons))
	for _, u := range unresolved {
		byReason[u.Reason]++
	}
	for _, r := range reasons {
		metrics.SetNodesPriceUnresolved(r, byReason[r])
	}
	metrics.SetPriceHealthLastSuccess(c.now())

	if len(unresolved) > 0 {
		log.Info("Karpenter prices these nodes at zero and will not consolidate them; see docs/ccm-zone-label.md",
			"count", len(unresolved), "nodes", sample(unresolved, c.scans*maxLoggedNodes))
	}
	c.scans++
	return reconciler.Result{RequeueAfter: interval}, nil
}

// sample returns up to maxLoggedNodes entries starting at offset, wrapping, so
// successive scans name different nodes of a large list.
func sample(all []unpricedNode, offset int) []unpricedNode {
	if len(all) <= maxLoggedNodes {
		return all
	}
	out := make([]unpricedNode, maxLoggedNodes)
	for i := range out {
		out[i] = all[(offset+i)%len(all)]
	}
	return out
}

// scan returns the registered nodes of this provider's NodePools whose price does
// not resolve, using the catalogue and lookup core's disruption controller uses.
func (c *Controller) scan(ctx context.Context) ([]unpricedNode, error) {
	catalogues, err := c.catalogues(ctx)
	if err != nil {
		return nil, err
	}
	// The label filter keeps control-plane and other nodes Karpenter does not own
	// out of the count. The client is cached, so this filters in memory.
	nodes := &corev1.NodeList{}
	if err := c.kubeClient.List(ctx, nodes, client.HasLabels{karpv1.NodePoolLabelKey}); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}

	var unresolved []unpricedNode
	for i := range nodes.Items {
		labels := nodes.Items[i].Labels
		// Until registration, core prices a node from its NodeClaim's labels
		// (StateNode.Labels), and registration is what writes them onto the Node.
		// An unregistered node is mid-handshake, not broken.
		if labels[karpv1.NodeRegisteredLabelKey] != "true" {
			continue
		}
		// Not one of this provider's NodePools, or one core skips as well
		// (unevaluated overlays, no instance types): core does not price it.
		catalogue, ok := catalogues[labels[karpv1.NodePoolLabelKey]]
		if !ok {
			continue
		}
		u := unpricedNode{
			Node:         nodes.Items[i].Name,
			InstanceType: labels[corev1.LabelInstanceTypeStable],
			Zone:         labels[corev1.LabelTopologyZone],
			CapacityType: labels[karpv1.CapacityTypeLabelKey],
		}
		it := catalogue[u.InstanceType]
		switch {
		case u.InstanceType == "" || u.Zone == "" || u.CapacityType == "":
			u.Reason = reasonLabelMissing
		case it == nil:
			u.Reason = reasonInstanceTypeUnknown
		case disruptionutils.ResolveOfferingPrice(labels, it) <= 0:
			u.Reason = reasonOfferingUnresolved
		default:
			continue
		}
		unresolved = append(unresolved, u)
	}
	return unresolved, nil
}

// catalogues returns, for each NodePool this provider serves, the instance types
// core prices that pool's nodes against, by name. It mirrors core's
// BuildNodePoolMap except that a catalogue error fails the scan: core logs and
// skips the pool, but here a skipped pool would look healthy.
func (c *Controller) catalogues(ctx context.Context) (map[string]map[string]*karpcp.InstanceType, error) {
	nodePools, err := nodepoolutils.ListManaged(ctx, c.kubeClient, c.cloudProvider)
	if err != nil {
		return nil, fmt.Errorf("listing nodepools: %w", err)
	}
	out := make(map[string]map[string]*karpcp.InstanceType, len(nodePools))
	for _, np := range nodePools {
		its, err := c.cloudProvider.GetInstanceTypes(ctx, np)
		if karpcp.IsUnevaluatedNodePoolError(err) || (err == nil && len(its) == 0) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("listing instance types for nodepool %s: %w", np.Name, err)
		}
		byName := make(map[string]*karpcp.InstanceType, len(its))
		for _, it := range its {
			byName[it.Name] = it
		}
		out[np.Name] = byName
	}
	return out, nil
}

// Register wires the controller into the manager.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}
