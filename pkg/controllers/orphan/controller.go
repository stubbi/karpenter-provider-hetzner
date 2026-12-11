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
//     NodeClaims are lost wholesale (#53), Ready or not. A Node without it
//     joined without a NodeClaim and is deleted after the server.
//
// More than one Node with the same provider ID is ambiguous and protects the
// server. The NodeClaim and Node are read again, past the cache, right before
// the delete, and the Node is deleted only if it is unchanged since then. If
// the server delete fails, the Node is left alone. A server already deleting is
// not deleted again, but its Node still is, so a failed Node delete is retried
// on the next sweep.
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
	nodesByID := make(map[string][]*corev1.Node, len(nodes.Items))
	for i := range nodes.Items {
		if id := nodes.Items[i].Spec.ProviderID; id != "" {
			nodesByID[id] = append(nodesByID[id], &nodes.Items[i])
		}
	}

	for _, s := range candidates {
		nodeClaim := s.Labels[apiv1.ServerLabelNodeClaim]
		providerID := instance.FormatProviderID(s.ID)
		if claimed[nodeClaim] {
			continue
		}
		var node *corev1.Node
		switch matches := nodesByID[providerID]; len(matches) {
		case 0:
		case 1:
			node = matches[0]
		default:
			log.Info("not reclaiming server: several Nodes have its provider ID", "serverID", s.ID, "providerID", providerID)
			continue
		}

		node, ok, err := c.recheck(ctx, nodeClaim, providerID, node)
		if err != nil {
			return reconciler.Result{}, err
		}
		if !ok {
			continue
		}
		if s.Status != hcloud.ServerStatusDeleting {
			log.Info("reclaiming orphaned server: its nodeclaim no longer exists and karpenter never registered it",
				"serverID", s.ID, "name", s.Name, "nodeClaim", nodeClaim, "age", now.Sub(s.Created).Round(time.Second).String())
			if err := c.instances.Delete(ctx, providerID); err != nil && !karpcp.IsNodeClaimNotFoundError(err) {
				log.Error(err, "reclaiming orphaned server", "serverID", s.ID)
				continue
			}
			metrics.RecordOrphanReclaimed()
		}
		if node != nil {
			c.deleteNode(ctx, node, s.ID)
		}
	}
	return reconciler.Result{RequeueAfter: interval}, nil
}

// isRegistered reports whether core registered the Node for a NodeClaim.
func isRegistered(n *corev1.Node) bool {
	_, ok := n.Labels[karpv1.NodeRegisteredLabelKey]
	return ok
}

// recheck reads the NodeClaim and Node again past the cache. It reports false
// if the NodeClaim exists, the Node is registered, or the Node changed identity
// or provider ID since the sweep's list. It returns the Node as read now, or nil
// if it is gone.
func (c *Controller) recheck(ctx context.Context, nodeClaim, providerID string, node *corev1.Node) (*corev1.Node, bool, error) {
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
	if live.UID != node.UID || live.Spec.ProviderID != providerID || isRegistered(live) {
		return nil, false, nil
	}
	return live, true, nil
}

// deleteNode deletes the unregistered Node of a reclaimed server, only if it is
// still the version the recheck read. A Node already gone counts as deleted; a
// changed one is left for the next sweep to judge.
func (c *Controller) deleteNode(ctx context.Context, node *corev1.Node, serverID int64) {
	log := logf.FromContext(ctx).WithName(c.Name())
	err := c.kubeClient.Delete(ctx, node, client.Preconditions{UID: &node.UID, ResourceVersion: &node.ResourceVersion})
	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "deleting the unregistered node of a reclaimed server", "node", node.Name, "serverID", serverID)
		return
	}
	log.Info("deleted the unregistered node of a reclaimed server", "node", node.Name, "serverID", serverID)
}

// Register wires the controller into the manager as a singleton loop.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}
