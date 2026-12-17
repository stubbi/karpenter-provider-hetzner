package cloudprovider_test

import (
	"context"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/state/nodepoolhealth"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/cloudprovider"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/imagefamily"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instancetype"
)

// clockWaiter stands in for the action wait: it moves the fake clock by took,
// as a wait that long would, runs then if set, and returns err.
type clockWaiter struct {
	clk  *clocktesting.FakeClock
	took time.Duration
	then func()
	err  error
}

func (w *clockWaiter) WaitFor(context.Context, ...*hcloud.Action) error {
	w.clk.Step(w.took)
	if w.then != nil {
		w.then()
	}
	return w.err
}

// lifecycleHarness runs core's NodeClaim lifecycle controller (launch,
// registration, initialization, liveness, finalization) against this provider
// on a fake clock. No Node ever joins, so every NodeClaim ends by timeout.
type lifecycleHarness struct {
	clk   *clocktesting.FakeClock
	start time.Time
	kube  client.Client
	fsc   *fakeServerClient
	wait  *clockWaiter
	cp    *cloudprovider.CloudProvider
	ctrl  *lifecycle.Controller
}

func newLifecycleHarness(t *testing.T) *lifecycleHarness {
	t.Helper()
	_ = apiv1.SchemeBuilder.AddToScheme(scheme.Scheme)
	clk := clocktesting.NewFakeClock(time.Now())
	claim := createNodeClaim()
	claim.UID = "claim-uid"
	// Core starts Launched at the NodeClaim's creation time, so LaunchTimeout
	// counts from here. The fake client leaves it unset.
	claim.CreationTimestamp = metav1.NewTime(clk.Now())
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithObjects(baselineNodeClass(), claim).
		WithStatusSubresource(&karpv1.NodeClaim{}).
		WithIndex(&corev1.Node{}, "spec.providerID", func(o client.Object) []string {
			return []string{o.(*corev1.Node).Spec.ProviderID}
		}).
		// Writes fail once the caller's context is done, as against a real API server.
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}, withAction: true}
	wait := &clockWaiter{clk: clk}
	cp := cloudprovider.NewCloudProvider(kube,
		instance.NewProviderWithWaiter(fsc, "test-cluster", wait),
		instancetype.NewProvider(&fakeServerTypeClient{types: []*hcloud.ServerType{cx22Type()}}),
		imagefamily.NewProvider(&fakeImageClient{images: []*hcloud.Image{{ID: 42, Description: "Ubuntu 24.04", Architecture: hcloud.ArchitectureX86}}}))
	h := &lifecycleHarness{clk: clk, start: clk.Now(), kube: kube, fsc: fsc, wait: wait, cp: cp}
	h.restart()
	return h
}

// restart replaces the lifecycle controller, dropping what core keeps in memory
// (its launch cache), as a controller restart or leader handover does.
func (h *lifecycleHarness) restart() {
	cluster := state.NewCluster(h.clk, h.kube, h.cp)
	h.ctrl = lifecycle.NewController(h.clk, h.kube, h.cp, events.NewRecorder(record.NewFakeRecorder(100)), cluster, nodepoolhealth.NewState(), nil)
}

// reconcile runs one lifecycle reconcile and reports whether the NodeClaim
// still exists. Launch errors are expected in some cases and are not fatal.
func (h *lifecycleHarness) reconcile(t *testing.T, ctx context.Context) bool {
	t.Helper()
	nc := &karpv1.NodeClaim{}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "claim"}, nc); apierrors.IsNotFound(err) {
		return false
	} else if err != nil {
		t.Fatal(err)
	}
	_, _ = h.ctrl.Reconcile(ctx, nc)
	return true
}

// providerID returns the stored NodeClaim's provider ID, or "" if it has none
// or is gone.
func (h *lifecycleHarness) providerID(t *testing.T) string {
	t.Helper()
	nc := &karpv1.NodeClaim{}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "claim"}, nc); err != nil {
		return ""
	}
	return nc.Status.ProviderID
}

// runToEnd reconciles a minute apart until the NodeClaim is gone, then
// requires that every server it created was deleted. After each reconcile,
// every server must be the one the NodeClaim records, so the finalizer can
// delete it.
func (h *lifecycleHarness) runToEnd(t *testing.T) {
	t.Helper()
	for i := 0; i < 60; i++ {
		alive := h.reconcile(t, context.Background())
		for id := range h.fsc.servers {
			if got := h.providerID(t); got != instance.FormatProviderID(id) {
				t.Fatalf("at +%s server %d exists but the NodeClaim records %q: nothing will delete it",
					h.elapsed(), id, got)
			}
		}
		if !alive {
			return
		}
		h.clk.Step(time.Minute)
	}
	t.Fatal("the NodeClaim never finished")
}

func (h *lifecycleHarness) elapsed() time.Duration { return h.clk.Since(h.start).Round(time.Minute) }

// The #133 case: hcloud accepts the server, the wait fails after core's
// LaunchTimeout, and liveness runs in the same reconcile. The server must end
// up recorded on the NodeClaim and deleted by its finalizer.
func TestLifecycle_WaitFailsAfterLaunchTimeout(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took, h.wait.err = lifecycle.LaunchTimeout+time.Minute, context.DeadlineExceeded
	h.runToEnd(t)
}

// A retry that starts near the timeout: earlier attempts fail before hcloud
// accepts anything, so the retry submits a new server and its wait crosses the
// limit, which counts from the NodeClaim's creation, not from this attempt.
func TestLifecycle_RetryNearLaunchTimeout(t *testing.T) {
	h := newLifecycleHarness(t)
	h.fsc.createErr = hcloud.Error{Code: hcloud.ErrorCodeServiceError, Message: "try again"}
	for h.clk.Since(h.start) < lifecycle.LaunchTimeout-time.Minute {
		if !h.reconcile(t, context.Background()) {
			t.Fatal("the NodeClaim was deleted before the retry")
		}
		h.clk.Step(30 * time.Second)
	}
	if len(h.fsc.servers) != 0 {
		t.Fatal("a failing create left a server")
	}
	h.fsc.createErr = nil
	h.wait.took, h.wait.err = 2*time.Minute, context.DeadlineExceeded
	h.runToEnd(t)
}

// A slow create that succeeds after LaunchTimeout launches normally, because
// launch marks the NodeClaim Launched before liveness runs.
func TestLifecycle_SlowSuccessfulCreate(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took = lifecycle.LaunchTimeout + time.Minute
	h.reconcile(t, context.Background())
	if h.providerID(t) == "" {
		t.Fatal("slow successful create was not recorded")
	}
	h.runToEnd(t)
}

// The create action reports failure but the server stays. The NodeClaim
// records it, and the registration timeout and finalizer delete it.
func TestLifecycle_ActionFailsServerKept(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took, h.wait.err = time.Minute, hcloud.ActionError{Code: "server_error", Message: "boot failed"}
	h.reconcile(t, context.Background())
	if got := h.providerID(t); got != instance.FormatProviderID(100) {
		t.Fatalf("provider ID %q after a failed action, want server 100 recorded", got)
	}
	h.runToEnd(t)
}

// The create action fails and hcloud removes the server, as a placement failure
// under a stockout does. The launch fails as insufficient capacity, so core
// deletes the NodeClaim and retries elsewhere at once instead of waiting out
// the registration timeout on a server that no longer exists.
func TestLifecycle_ActionFailsServerRemoved(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took, h.wait.err = time.Minute, hcloud.ActionError{Code: "resource_unavailable", Message: "resource is currently unavailable"}
	h.wait.then = func() { clear(h.fsc.servers) }
	h.reconcile(t, context.Background())
	if got := h.providerID(t); got != "" {
		t.Fatalf("provider ID %q recorded for a server hcloud removed", got)
	}
	h.runToEnd(t)
	if h.elapsed() > 5*time.Minute {
		t.Fatalf("the NodeClaim took %s to go, want well under the registration timeout", h.elapsed())
	}
	if h.fsc.nextID != 101 {
		t.Fatalf("created %d servers, want 1", h.fsc.nextID-100)
	}
}

// The caller's context is cancelled during the wait, as on a rolling update or
// leader handover, so the launch's status write fails too. After a restart the
// next reconcile, on a fresh context, must call Create again and adopt the
// server rather than create a second one.
func TestLifecycle_CancelledWaitAdoptedAfterRestart(t *testing.T) {
	h := newLifecycleHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.wait.took, h.wait.err, h.wait.then = time.Minute, context.Canceled, cancel
	h.reconcile(t, ctx)
	if got := h.providerID(t); got != "" {
		t.Fatalf("provider ID %q persisted through a cancelled context; the test needs the write to fail", got)
	}
	h.wait.took, h.wait.err, h.wait.then = 0, nil, nil
	h.restart()
	lookups := h.fsc.listCalls
	h.reconcile(t, context.Background())
	if h.fsc.listCalls == lookups {
		t.Fatal("the reconcile after the restart never reached the provider's Create")
	}
	if got := h.providerID(t); got != instance.FormatProviderID(100) || len(h.fsc.servers) != 1 {
		t.Fatalf("provider ID %q with %d servers, want server 100 adopted alone", got, len(h.fsc.servers))
	}
	h.runToEnd(t)
}
