// Package orphan reclaims Hetzner servers this cluster created for a NodeClaim
// that no longer exists and that Karpenter never registered as a Node.
//
// Core cannot do this. Its garbage collector only removes NodeClaims whose
// instance vanished; the reverse direction -- an instance whose NodeClaim
// vanished before a provider ID was recorded -- has no owner upstream. Create
// adopts a server on retry (see instance.Provider.findForNodeClaim), which
// closes the leak whenever the NodeClaim survives; this controller handles the
// rest, e.g. a NodeClaim deleted by core's registration timeout while its
// server was still booting. Such a server may still join as a Node that keeps
// core's unregistered taint forever; that Node is deleted with it (#128).
package orphan

import (
	"context"
	"fmt"
	"time"

	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/metrics"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
)

// interval is how often managed servers are swept. One paginated list call per
// sweep; orphans are rare and the grace period is long, so there is no value in
// sweeping often.
const interval = 5 * time.Minute

// Instances is the subset of instance.Provider the controller needs. List is
// scoped to this cluster's managed servers; Delete refuses anything else.
type Instances interface {
	List(ctx context.Context) ([]*hcloud.Server, error)
	Delete(ctx context.Context, providerID string) error
}

// Controller deletes orphaned servers.
type Controller struct {
	kubeClient client.Client
	// apiReader reads past the cache, to recheck a server right before it is
	// deleted.
	apiReader   client.Reader
	instances   Instances
	gracePeriod time.Duration
	now         func() time.Time
}

// NewController returns an orphan controller. gracePeriod is how old a server
// must be before it is considered: it has to outlast a slow boot plus core's
// registration timeout, so a server whose NodeClaim is merely being created is
// never touched.
func NewController(kubeClient client.Client, apiReader client.Reader, instances Instances, gracePeriod time.Duration, now func() time.Time) *Controller {
	return &Controller{kubeClient: kubeClient, apiReader: apiReader, instances: instances, gracePeriod: gracePeriod, now: now}
}

// Name is the controller name.
func (c *Controller) Name() string { return "instance.orphan" }

// Reconcile runs one sweep.
//
// A server is reclaimed only when ALL of these hold:
//   - it carries this cluster's managed-by and cluster labels (List and Delete
//     both enforce that);
//   - it carries a karpenter.sh/nodeclaim label: servers without one were not
//     created for a NodeClaim and are never touched;
//   - it is older than the grace period;
//   - no NodeClaim of that name exists;
//   - no Node with its provider ID carries karpenter.sh/registered. Core sets
//     that label when it registers a Node, so it protects a working fleet if
//     NodeClaims are lost wholesale (#53), Ready or not. A Node without it has
//     no NodeClaim to register it, and is deleted once hcloud accepts the
//     server delete.
//
// Several Nodes with one provider ID protect the server. The cache only
// decides the fast path: a cached registered Node skips the server without a
// live read. Anything else is decided on one uncached Node list per sweep, so a
// Node the cache has not seen yet, or one replaced under another name, still
// protects its server. The NodeClaim is read again past the cache right before
// the server delete, and the Node right before its own delete.
//
// Any read failure aborts the sweep without deleting anything further.
func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	log := logf.FromContext(ctx).WithName(c.Name())

	servers, err := c.instances.List(ctx)
	if err != nil {
		return reconciler.Result{}, fmt.Errorf("listing servers: %w", err)
	}
	now := c.now()
	var candidates []*hcloud.Server
	for _, s := range servers {
		if s.Labels[apiv1.ServerLabelNodeClaim] == "" {
			continue
		}
		if s.Created.IsZero() || now.Sub(s.Created) < c.gracePeriod {
			continue
		}
		candidates = append(candidates, s)
	}
	if len(candidates) == 0 {
		return reconciler.Result{RequeueAfter: interval}, nil
	}

	nodeClaims := &karpv1.NodeClaimList{}
	if err := c.kubeClient.List(ctx, nodeClaims); err != nil {
		return reconciler.Result{}, fmt.Errorf("listing nodeclaims: %w", err)
	}
	claimed := make(map[string]bool, len(nodeClaims.Items))
	for _, nc := range nodeClaims.Items {
		claimed[nc.Name] = true
	}
	nodes := &corev1.NodeList{}
	if err := c.kubeClient.List(ctx, nodes); err != nil {
		return reconciler.Result{}, fmt.Errorf("listing nodes: %w", err)
	}
	cached := byProviderID(nodes.Items)
	var live map[string][]*corev1.Node

	for _, s := range candidates {
		nodeClaim := s.Labels[apiv1.ServerLabelNodeClaim]
		providerID := instance.FormatProviderID(s.ID)
		if claimed[nodeClaim] {
			continue
		}
		if m := cached[providerID]; len(m) == 1 && isRegistered(m[0]) {
			continue
		}
		if live == nil {
			liveNodes := &corev1.NodeList{}
			if err := c.apiReader.List(ctx, liveNodes); err != nil {
				return reconciler.Result{}, fmt.Errorf("listing nodes past the cache: %w", err)
			}
			live = byProviderID(liveNodes.Items)
		}
		node, ok := unregisteredNode(cached[providerID], live[providerID])
		if !ok {
			log.Info("not reclaiming server: a registered, duplicate or replaced Node has its provider ID", "serverID", s.ID, "providerID", providerID)
			continue
		}
		if s.Status != hcloud.ServerStatusDeleting {
			if _, ok, err := c.recheck(ctx, nodeClaim, nil); err != nil {
				return reconciler.Result{}, err
			} else if !ok {
				continue
			}
			log.Info("reclaiming orphaned server: its nodeclaim no longer exists and karpenter never registered it",
				"serverID", s.ID, "name", s.Name, "nodeClaim", nodeClaim, "age", now.Sub(s.Created).Round(time.Second).String())
			if err := c.instances.Delete(ctx, providerID); err != nil && !karpcp.IsNodeClaimNotFoundError(err) {
				log.Error(err, "reclaiming orphaned server", "serverID", s.ID)
				continue
			}
			metrics.RecordOrphanReclaimed()
		}
		if node == nil {
			continue
		}
		// Read the Node again for the delete's precondition: the server delete
		// may have taken a while. A server already deleting gets here on later
		// sweeps, so a failed Node delete is retried while hcloud still lists it.
		live, ok, err := c.recheck(ctx, nodeClaim, node)
		if err != nil {
			return reconciler.Result{}, err
		}
		if !ok || live == nil {
			continue
		}
		err = c.kubeClient.Delete(ctx, live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			log.Error(err, "deleting the unregistered node of a reclaimed server", "node", live.Name, "serverID", s.ID)
			continue
		}
		log.Info("deleted the unregistered node of a reclaimed server", "node", live.Name, "serverID", s.ID)
	}
	return reconciler.Result{RequeueAfter: interval}, nil
}

// byProviderID indexes Nodes by provider ID.
func byProviderID(nodes []corev1.Node) map[string][]*corev1.Node {
	m := make(map[string][]*corev1.Node, len(nodes))
	for i := range nodes {
		if id := nodes[i].Spec.ProviderID; id != "" {
			m[id] = append(m[id], &nodes[i])
		}
	}
	return m
}

// unregisteredNode decides from the live Nodes with a server's provider ID
// whether the server may be reclaimed, and returns the Node to delete with it
// (nil if there is none). It fails closed on several live Nodes, a registered
// Node, or a live Node that is not the one the cache holds.
func unregisteredNode(cached, live []*corev1.Node) (*corev1.Node, bool) {
	if len(live) > 1 {
		return nil, false
	}
	if len(live) == 0 {
		return nil, true
	}
	n := live[0]
	if isRegistered(n) || (len(cached) == 1 && cached[0].UID != n.UID) {
		return nil, false
	}
	return n, true
}

// isRegistered reports whether core registered the Node for a NodeClaim.
func isRegistered(n *corev1.Node) bool {
	_, ok := n.Labels[karpv1.NodeRegisteredLabelKey]
	return ok
}

// recheck reads the NodeClaim and, if node is set, the Node again past the
// cache. It reports false if the NodeClaim exists, or the Node is registered or
// was replaced since it was listed. It returns the Node as read now, or nil if
// it is gone or not asked for.
func (c *Controller) recheck(ctx context.Context, nodeClaim string, node *corev1.Node) (*corev1.Node, bool, error) {
	err := c.apiReader.Get(ctx, client.ObjectKey{Name: nodeClaim}, &karpv1.NodeClaim{})
	if err == nil {
		return nil, false, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, false, fmt.Errorf("rechecking nodeclaim %q: %w", nodeClaim, err)
	}
	if node == nil {
		return nil, true, nil
	}
	live := &corev1.Node{}
	if err := c.apiReader.Get(ctx, client.ObjectKey{Name: node.Name}, live); apierrors.IsNotFound(err) {
		return nil, true, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("rechecking node %q: %w", node.Name, err)
	}
	if live.UID != node.UID || isRegistered(live) {
		return nil, false, nil
	}
	return live, true, nil
}

// Register wires the controller into the manager as a singleton loop.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}
