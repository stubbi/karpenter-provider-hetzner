package orphan

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
)

var now = time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)

const grace = 30 * time.Minute

type fakeInstances struct {
	servers   []*hcloud.Server
	listErr   error
	deleteErr error
	onDelete  func()
	deleted   []string
}

func (f *fakeInstances) List(context.Context) ([]*hcloud.Server, error) { return f.servers, f.listErr }

// Delete starts a delete the way hcloud does: the server stays listed, now
// deleting.
func (f *fakeInstances) Delete(_ context.Context, providerID string) error {
	f.deleted = append(f.deleted, providerID)
	if f.onDelete != nil {
		f.onDelete()
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	for _, s := range f.servers {
		if instance.FormatProviderID(s.ID) == providerID {
			s.Status = hcloud.ServerStatusDeleting
		}
	}
	return nil
}

func server(id int64, nodeClaim string, age time.Duration) *hcloud.Server {
	labels := map[string]string{apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy, apiv1.ServerLabelCluster: "c"}
	if nodeClaim != "" {
		labels[apiv1.ServerLabelNodeClaim] = nodeClaim
	}
	return &hcloud.Server{ID: id, Name: nodeClaim, Labels: labels, Created: now.Add(-age), Status: hcloud.ServerStatusRunning}
}

// fakeKube returns a fake API server holding objs.
func fakeKube(objs ...client.Object) client.WithWatch {
	// Importing karpv1 registers NodeClaim into client-go's scheme.
	return fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objs...).Build()
}

// newController reads and writes one fake API server; tests that need the
// cache and the live reader to disagree replace apiReader.
func newController(t *testing.T, inst *fakeInstances, objs ...client.Object) *Controller {
	t.Helper()
	kube := fakeKube(objs...)
	return NewController(kube, kube, inst, grace, func() time.Time { return now })
}

// node returns a Node for server id; registered adds core's registration label,
// otherwise it carries core's unregistered taint.
func node(name string, id int64, registered bool) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec:       corev1.NodeSpec{ProviderID: instance.FormatProviderID(id)},
	}
	if registered {
		n.Labels = map[string]string{karpv1.NodeRegisteredLabelKey: "true"}
	} else {
		n.Spec.Taints = []corev1.Taint{{Key: karpv1.UnregisteredTaintKey, Effect: corev1.TaintEffectNoExecute}}
	}
	return n
}

// nodeExists reports whether the Node is still stored.
func nodeExists(t *testing.T, c *Controller, name string) bool {
	t.Helper()
	err := c.kubeClient.Get(context.Background(), client.ObjectKey{Name: name}, &corev1.Node{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// TestReconcile_ReclaimsOnlyOrphans covers every branch of the ownership test in
// one sweep: only a server that is old enough, labelled for a NodeClaim, whose
// NodeClaim is gone and which no registered Node references, is deleted.
func TestReconcile_ReclaimsOnlyOrphans(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{
		server(1, "orphan", 2*time.Hour),     // deleted
		server(2, "young", 5*time.Minute),    // kept: within the grace period
		server(3, "", 2*time.Hour),           // kept: no nodeclaim label
		server(4, "live-claim", 2*time.Hour), // kept: NodeClaim exists
		server(5, "registered", 2*time.Hour), // kept: a registered Node references it
		server(6, "orphan-at-grace", grace),  // deleted: exactly at the grace period
	}}
	deleting := server(7, "being-deleted", 2*time.Hour)
	deleting.Status = hcloud.ServerStatusDeleting
	inst.servers = append(inst.servers, deleting) // kept: already going away, and no Node to delete

	c := newController(t, inst,
		&karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "live-claim"}},
		node("n5", 5, true),
	)
	res, err := c.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(inst.deleted)
	want := []string{instance.FormatProviderID(1), instance.FormatProviderID(6)}
	if len(inst.deleted) != len(want) || inst.deleted[0] != want[0] || inst.deleted[1] != want[1] {
		t.Errorf("deleted %v, want %v", inst.deleted, want)
	}
	if res.RequeueAfter != interval {
		t.Errorf("requeue after %v, want %v", res.RequeueAfter, interval)
	}
}

// TestReconcile_ListFailureDeletesNothing makes sure an unreadable server list is
// an error, not an empty fleet.
func TestReconcile_ListFailureDeletesNothing(t *testing.T) {
	inst := &fakeInstances{listErr: errors.New("rate limited")}
	c := newController(t, inst)
	if _, err := c.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the list error")
	}
	if len(inst.deleted) != 0 {
		t.Errorf("deleted %v after a failed list", inst.deleted)
	}
}

// TestReconcile_NothingOldEnoughSkipsKubeReads keeps the common case cheap: with
// no candidate, NodeClaims and Nodes are not listed at all.
func TestReconcile_NothingOldEnoughSkipsKubeReads(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "young", time.Minute)}}
	// A client without the karpenter types registered fails any NodeClaim list,
	// so this passes only if the sweep never lists them.
	scheme := runtime.NewScheme()
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	c := NewController(kube, kube, inst, grace, func() time.Time { return now })
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatalf("sweep with no candidates touched the API server: %v", err)
	}
	if len(inst.deleted) != 0 {
		t.Errorf("deleted %v", inst.deleted)
	}
}

// TestReconcile_UnregisteredNodeDoesNotProtectOrphan is #128: a server whose
// NodeClaim is gone but which joined as a Node Karpenter never registered is
// reclaimed, and its Node deleted with it.
func TestReconcile_UnregisteredNodeDoesNotProtectOrphan(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "lost-claim", 2*time.Hour)}}
	c := newController(t, inst, node("lost-claim", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 1 || inst.deleted[0] != instance.FormatProviderID(1) {
		t.Errorf("deleted %v, want the orphan %s reclaimed", inst.deleted, instance.FormatProviderID(1))
	}
	if nodeExists(t, c, "lost-claim") {
		t.Error("the unregistered Node of the reclaimed server is still there")
	}
}

// TestReconcile_RegisteredNodesSurviveNodeClaimLoss is the #53 guard: with every
// NodeClaim gone, registered Nodes keep their servers, Ready or not, without a
// live read per server on every sweep.
func TestReconcile_RegisteredNodesSurviveNodeClaimLoss(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "a", 2*time.Hour), server(2, "b", 2*time.Hour)}}
	notReady := node("b", 2, true)
	notReady.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	c := newController(t, inst, node("a", 1, true), notReady)
	c.apiReader = interceptor.NewClient(fakeKube(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("unexpected live read")
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("unexpected live list")
		},
	})
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "a") || !nodeExists(t, c, "b") {
		t.Errorf("deleted %v; registered Nodes must keep their servers", inst.deleted)
	}
}

// TestReconcile_NodeClaimProtectsPendingRegistration: a Node still waiting for
// core to register it is left alone while its NodeClaim exists.
func TestReconcile_NodeClaimProtectsPendingRegistration(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "pending", 2*time.Hour)}}
	c := newController(t, inst, &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pending"}}, node("pending", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "pending") {
		t.Errorf("deleted %v; an existing NodeClaim must protect its server and Node", inst.deleted)
	}
}

// TestReconcile_DuplicateProviderIDFailsClosed: two Nodes claiming one server
// are ambiguous, so neither the server nor the Nodes are touched.
func TestReconcile_DuplicateProviderIDFailsClosed(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "dup", 2*time.Hour)}}
	c := newController(t, inst, node("dup", 1, false), node("dup-2", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "dup") || !nodeExists(t, c, "dup-2") {
		t.Errorf("deleted %v with two Nodes on one provider ID", inst.deleted)
	}
}

// TestReconcile_RechecksBeforeDeleting: the sweep's lists come from the cache,
// so anything that changed since is caught by the live read before the delete.
func TestReconcile_RechecksBeforeDeleting(t *testing.T) {
	replaced := node("n", 1, false)
	replaced.UID = "uid-new"
	for name, live := range map[string][]client.Object{
		"NodeClaim created since":          {&karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "c"}}, node("n", 1, false)},
		"Node registered since":            {node("n", 1, true)},
		"Node replaced since":              {replaced},
		"Node replaced under another name": {node("m", 1, false)},
	} {
		t.Run(name, func(t *testing.T) {
			inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
			c := newController(t, inst, node("n", 1, false))
			c.apiReader = fakeKube(live...)
			if _, err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(inst.deleted) != 0 || !nodeExists(t, c, "n") {
				t.Errorf("deleted %v after the live read disagreed with the cache", inst.deleted)
			}
		})
	}
}

// TestReconcile_RecheckFailureDeletesNothing: a failed live read aborts the sweep.
func TestReconcile_RecheckFailureDeletesNothing(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("n", 1, false))
	c.apiReader = interceptor.NewClient(fakeKube(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("apiserver unavailable")
		},
	})
	if _, err := c.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the recheck error")
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "n") {
		t.Errorf("deleted %v after a failed recheck", inst.deleted)
	}
}

// TestReconcile_NodeChangedDuringServerDelete: the Node is read again after the
// server delete. A routine update in that window does not block its delete; a
// registration does.
func TestReconcile_NodeChangedDuringServerDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		labels   map[string]string
		wantNode bool
	}{
		"status update":  {labels: map[string]string{"touched": "yes"}, wantNode: false},
		"registered now": {labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}, wantNode: true},
	} {
		t.Run(name, func(t *testing.T) {
			inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
			c := newController(t, inst, node("n", 1, false))
			inst.onDelete = func() {
				n := &corev1.Node{}
				if err := c.kubeClient.Get(context.Background(), client.ObjectKey{Name: "n"}, n); err != nil {
					t.Fatal(err)
				}
				n.Labels = tc.labels
				if err := c.kubeClient.Update(context.Background(), n); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := nodeExists(t, c, "n"); got != tc.wantNode {
				t.Errorf("Node exists = %v, want %v", got, tc.wantNode)
			}
		})
	}
}

// TestReconcile_NodeChangedAfterRecheckIsKept: the Node delete carries the
// recheck's UID and resourceVersion, so a Node updated between the last read
// and the delete is kept.
func TestReconcile_NodeChangedAfterRecheckIsKept(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("n", 1, false))
	kube := c.kubeClient.(client.WithWatch)
	c.apiReader = interceptor.NewClient(kube, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if n, ok := obj.(*corev1.Node); ok {
				// Another writer updates the Node right after this read.
				changed := n.DeepCopy()
				changed.Labels = map[string]string{"touched": "yes"}
				return cl.Update(ctx, changed)
			}
			return nil
		},
	})
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !nodeExists(t, c, "n") {
		t.Error("deleted a Node that changed after the recheck")
	}
}

// TestReconcile_ServerDeleteFailureKeepsNode: the Node goes only after hcloud
// accepted the server delete.
func TestReconcile_ServerDeleteFailureKeepsNode(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}, deleteErr: errors.New("rate limited")}
	c := newController(t, inst, node("n", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !nodeExists(t, c, "n") {
		t.Error("deleted the Node although the server delete failed")
	}
}

// TestReconcile_NodeDeleteRetriedWhileServerDeletes: hcloud deletes servers
// asynchronously. If the Node delete fails, the next sweep finds the server
// still deleting, does not delete it again, and retries the Node.
func TestReconcile_NodeDeleteRetriedWhileServerDeletes(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("n", 1, false))
	failOnce := true
	c.kubeClient = interceptor.NewClient(c.kubeClient.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if failOnce {
				failOnce = false
				return errors.New("apiserver unavailable")
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	for range 2 {
		if _, err := c.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if failOnce {
		t.Fatal("the first Node delete was meant to fail")
	}
	if len(inst.deleted) != 1 {
		t.Errorf("server deletes %v, want one: a deleting server must not be deleted again", inst.deleted)
	}
	if nodeExists(t, c, "n") {
		t.Error("the Node delete was not retried")
	}
}

// TestReconcile_StaleCacheMissesLiveRegisteredNode: the cache can lag the API
// server. A server is kept whenever a live registered Node has its provider ID,
// whatever the cache holds and whatever the Node is called.
func TestReconcile_StaleCacheMissesLiveRegisteredNode(t *testing.T) {
	for name, tc := range map[string]struct {
		cached []client.Object
		live   []client.Object
	}{
		"cached Node gone, replaced under another name": {
			cached: []client.Object{node("a", 1, false)},
			live:   []client.Object{node("b", 1, true)},
		},
		"registered duplicate the cache has not seen": {
			cached: []client.Object{node("a", 1, false)},
			live:   []client.Object{node("a", 1, false), node("b", 1, true)},
		},
		"registered Node the cache has not seen": {
			live: []client.Object{node("b", 1, true)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
			c := newController(t, inst, tc.cached...)
			c.apiReader = fakeKube(tc.live...)
			if _, err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(inst.deleted) != 0 {
				t.Errorf("deleted %v although a live registered Node has its provider ID", inst.deleted)
			}
		})
	}
}

// TestReconcile_LiveDuplicateFailsClosed: two live Nodes on one provider ID are
// ambiguous even if the cache saw only one, so nothing is deleted.
func TestReconcile_LiveDuplicateFailsClosed(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("a", 1, false))
	c.apiReader = fakeKube(node("a", 1, false), node("b", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "a") {
		t.Errorf("deleted %v with two live Nodes on one provider ID", inst.deleted)
	}
}

// TestReconcile_LiveNodeListFailureDeletesNothing: a failed live Node list aborts
// the sweep.
func TestReconcile_LiveNodeListFailureDeletesNothing(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("n", 1, false))
	c.apiReader = interceptor.NewClient(fakeKube(node("n", 1, false)), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("apiserver unavailable")
		},
	})
	if _, err := c.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the live list error")
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "n") {
		t.Errorf("deleted %v after a failed live Node list", inst.deleted)
	}
}

// TestReconcile_NodeRecreatedDuringServerDeleteIsKept: a Node deleted and
// recreated under the same name while the server delete ran is a different
// Node, so it is kept.
func TestReconcile_NodeRecreatedDuringServerDeleteIsKept(t *testing.T) {
	inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
	c := newController(t, inst, node("n", 1, false))
	inst.onDelete = func() {
		ctx := context.Background()
		if err := c.kubeClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}); err != nil {
			t.Fatal(err)
		}
		recreated := node("n", 1, false)
		recreated.UID = "uid-recreated"
		if err := c.kubeClient.Create(ctx, recreated); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !nodeExists(t, c, "n") {
		t.Error("deleted a Node recreated during the server delete")
	}
}

// TestReconcile_UnseenLiveNodeWaitsForCache: an unregistered live Node the
// cache has not seen keeps its server until a later sweep sees it in the cache
// too, however many Nodes the cache holds for that provider ID.
func TestReconcile_UnseenLiveNodeWaitsForCache(t *testing.T) {
	for name, cached := range map[string][]client.Object{
		"cache has no Node":    nil,
		"cache has two others": {node("a", 1, false), node("b", 1, false)},
	} {
		t.Run(name, func(t *testing.T) {
			inst := &fakeInstances{servers: []*hcloud.Server{server(1, "c", 2*time.Hour)}}
			c := newController(t, inst, cached...)
			c.apiReader = fakeKube(node("joined", 1, false))
			if _, err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(inst.deleted) != 0 {
				t.Errorf("deleted %v on a live Node the cache has not seen", inst.deleted)
			}
		})
	}
}

// TestReconcile_DeletingServerWithoutNodeNeedsNoLiveRead: a server hcloud is
// already deleting with no Node has nothing left to do, so it costs no live
// read and is not deleted again.
func TestReconcile_DeletingServerWithoutNodeNeedsNoLiveRead(t *testing.T) {
	deleting := server(1, "gone", 2*time.Hour)
	deleting.Status = hcloud.ServerStatusDeleting
	inst := &fakeInstances{servers: []*hcloud.Server{deleting}}
	c := newController(t, inst)
	c.apiReader = interceptor.NewClient(fakeKube(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("unexpected live read")
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("unexpected live list")
		},
	})
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 {
		t.Errorf("deleted %v; a deleting server must not be deleted again", inst.deleted)
	}
}

// TestReconcile_NodeClaimCreatedWhileServerDeletesKeepsNode: the retried Node
// delete of a server already deleting rechecks the NodeClaim too.
func TestReconcile_NodeClaimCreatedWhileServerDeletesKeepsNode(t *testing.T) {
	deleting := server(1, "c", 2*time.Hour)
	deleting.Status = hcloud.ServerStatusDeleting
	inst := &fakeInstances{servers: []*hcloud.Server{deleting}}
	c := newController(t, inst, node("n", 1, false))
	c.apiReader = fakeKube(&karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "c"}}, node("n", 1, false))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inst.deleted) != 0 || !nodeExists(t, c, "n") {
		t.Errorf("deleted %v or the Node although the NodeClaim exists again", inst.deleted)
	}
}
