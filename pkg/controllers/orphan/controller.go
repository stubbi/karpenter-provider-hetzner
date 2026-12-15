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
	"slices"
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
	// apiReader reads past the cache: the live Node list a server is judged on,
	// and the NodeClaim and Node right before their deletes.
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
// Several Nodes with one provider ID protect the server. The cache can only
// protect a server, never permit a reclaim: a cached registered Node skips it
// without a live read, and the rest are decided on one uncached Node list per
// sweep, where a Node the cache has not seen yet (a replacement under another
// name, or one that just joined) keeps the server until a later sweep. The
// NodeClaim is read again past the cache before the server or Node is deleted,
// and the Node again right before its own delete.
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

	var unprotected []*hcloud.Server
	for _, s := range candidates {
		if claimed[s.Labels[apiv1.ServerLabelNodeClaim]] {
			continue
		}
		m := cached[instance.FormatProviderID(s.ID)]
		// Protected by a cached registered Node, without a live read.
		if len(m) == 1 && isRegistered(m[0]) {
			continue
		}
		// Already deleting with no Node: nothing left to do.
		if s.Status == hcloud.ServerStatusDeleting && len(m) == 0 {
			continue
		}
		unprotected = append(unprotected, s)
	}
	if len(unprotected) == 0 {
		return reconciler.Result{RequeueAfter: interval}, nil
	}

	liveNodes := &corev1.NodeList{}
	if err := c.apiReader.List(ctx, liveNodes); err != nil {
		return reconciler.Result{}, fmt.Errorf("listing nodes past the cache: %w", err)
	}
	live := byProviderID(liveNodes.Items)
	for _, s := range unprotected {
		providerID := instance.FormatProviderID(s.ID)
		node, ok := unregisteredNode(cached[providerID], live[providerID])
		if !ok {
			log.Info("not reclaiming server: a registered, duplicate or replaced Node has its provider ID", "serverID", s.ID, "providerID", providerID)
			continue
		}
		if err := c.reclaim(ctx, s, node, now.Sub(s.Created)); err != nil {
			return reconciler.Result{}, err
		}
	}
	return reconciler.Result{RequeueAfter: interval}, nil
}

// reclaim deletes an orphaned server, unless hcloud is already deleting it,
// and then its unregistered Node, if it has one. A server already deleting gets
// here on later sweeps, so a failed Node delete is retried while hcloud still
// lists it. Only read failures are returned; a failed delete is logged and
// retried on the next sweep.
func (c *Controller) reclaim(ctx context.Context, s *hcloud.Server, node *corev1.Node, age time.Duration) error {
	log := logf.FromContext(ctx).WithName(c.Name())
	nodeClaim := s.Labels[apiv1.ServerLabelNodeClaim]
	if gone, err := c.nodeClaimGone(ctx, nodeClaim); err != nil || !gone {
		return err
	}
	if s.Status != hcloud.ServerStatusDeleting {
		log.Info("reclaiming orphaned server: its nodeclaim no longer exists and karpenter never registered it",
			"serverID", s.ID, "name", s.Name, "nodeClaim", nodeClaim, "age", age.Round(time.Second).String())
		if err := c.instances.Delete(ctx, instance.FormatProviderID(s.ID)); err != nil && !karpcp.IsNodeClaimNotFoundError(err) {
			log.Error(err, "reclaiming orphaned server", "serverID", s.ID)
			return nil
		}
		metrics.RecordOrphanReclaimed()
	}
	if node == nil {
		return nil
	}
	// Read the Node again for the delete's precondition: the server delete may
	// have taken a while.
	current, err := c.currentNode(ctx, node)
	if err != nil {
		return err
	}
	if current == nil {
		log.Info("kept node: gone, replaced or registered since the sweep listed it", "node", node.Name, "serverID", s.ID)
		return nil
	}
	err = c.kubeClient.Delete(ctx, current, client.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		log.Error(err, "deleting the unregistered node of a reclaimed server", "node", current.Name, "serverID", s.ID)
		return nil
	}
	log.Info("deleted the unregistered node of a reclaimed server", "node", current.Name, "serverID", s.ID)
	return nil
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
// Node, or a live Node the cache has not seen: a replacement, or a Node that
// joined since the cache synced, which the next sweep judges again.
func unregisteredNode(cached, live []*corev1.Node) (*corev1.Node, bool) {
	if len(live) > 1 {
		return nil, false
	}
	if len(live) == 0 {
		return nil, true
	}
	n := live[0]
	seen := slices.ContainsFunc(cached, func(c *corev1.Node) bool { return c.UID == n.UID })
	if isRegistered(n) || !seen {
		return nil, false
	}
	return n, true
}

// isRegistered reports whether core registered the Node for a NodeClaim.
func isRegistered(n *corev1.Node) bool {
	_, ok := n.Labels[karpv1.NodeRegisteredLabelKey]
	return ok
}

// nodeClaimGone reads the NodeClaim past the cache and reports whether it is
// gone.
func (c *Controller) nodeClaimGone(ctx context.Context, name string) (bool, error) {
	err := c.apiReader.Get(ctx, client.ObjectKey{Name: name}, &karpv1.NodeClaim{})
	if err == nil {
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("rechecking nodeclaim %q: %w", name, err)
	}
	return true, nil
}

// currentNode reads the Node past the cache. It returns nil if the Node is
// gone, was replaced since it was listed, or is registered now.
func (c *Controller) currentNode(ctx context.Context, n *corev1.Node) (*corev1.Node, error) {
	current := &corev1.Node{}
	if err := c.apiReader.Get(ctx, client.ObjectKey{Name: n.Name}, current); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("rechecking node %q: %w", n.Name, err)
	}
	if current.UID != n.UID || isRegistered(current) {
		return nil, nil
	}
	return current, nil
}

// Register wires the controller into the manager as a singleton loop.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}
