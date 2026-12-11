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

// failWritesOnDoneContext makes NodeClaim writes fail once the caller's context
// is done, as they would against a real API server.
func failWritesOnDoneContext() interceptor.Funcs {
	return interceptor.Funcs{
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
	}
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
		WithInterceptorFuncs(failWritesOnDoneContext()).
		Build()
	fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}, withAction: true}
	wait := &clockWaiter{clk: clk}
	cp := cloudprovider.NewCloudProvider(kube,
		instance.NewProviderWithWaiter(fsc, "test-cluster", wait),
		instancetype.NewProvider(&fakeServerTypeClient{types: []*hcloud.ServerType{cx22Type()}}),
		imagefamily.NewProvider(&fakeImageClient{images: []*hcloud.Image{{ID: 42, Description: "Ubuntu 24.04", Architecture: hcloud.ArchitectureX86}}}))
	ctrl := lifecycle.NewController(clk, kube, cp, events.NewRecorder(record.NewFakeRecorder(100)), nodepoolhealth.NewState(), nil)
	return &lifecycleHarness{clk: clk, start: clk.Now(), kube: kube, fsc: fsc, wait: wait, ctrl: ctrl}
}

// reconcile runs one lifecycle reconcile and reports whether the NodeClaim
// still exists. Launch errors are expected in some cases and are not fatal.
func (h *lifecycleHarness) reconcile(t *testing.T) bool {
	t.Helper()
	return h.reconcileWith(t, context.Background())
}

// reconcileWith is reconcile with the caller's context.
func (h *lifecycleHarness) reconcileWith(t *testing.T, ctx context.Context) bool {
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
		alive := h.reconcile(t)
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
		if !h.reconcile(t) {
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
	h.reconcile(t)
	if h.providerID(t) == "" {
		t.Fatal("slow successful create was not recorded")
	}
	h.runToEnd(t)
}

// A server left by an earlier attempt whose status patch was lost is adopted
// by the next launch, not duplicated.
func TestLifecycle_AdoptsServerFromEarlierAttempt(t *testing.T) {
	h := newLifecycleHarness(t)
	h.fsc.servers[7] = &hcloud.Server{ID: 7, Name: "claim", Labels: map[string]string{
		apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy,
		apiv1.ServerLabelCluster:   "test-cluster",
		apiv1.ServerLabelNodeClaim: "claim",
	}}
	h.reconcile(t)
	if got := h.providerID(t); got != instance.FormatProviderID(7) || len(h.fsc.servers) != 1 {
		t.Fatalf("provider ID %q with %d servers, want server 7 adopted alone", got, len(h.fsc.servers))
	}
	h.runToEnd(t)
}

// The create action reports failure but the server stays. The NodeClaim
// records it, and the registration timeout and finalizer delete it.
func TestLifecycle_ActionFailsServerKept(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took, h.wait.err = time.Minute, hcloud.ActionError{Code: "server_error", Message: "boot failed"}
	h.reconcile(t)
	if got := h.providerID(t); got != instance.FormatProviderID(100) {
		t.Fatalf("provider ID %q after a failed action, want server 100 recorded", got)
	}
	h.runToEnd(t)
}

// The create action fails and hcloud removes the server. The NodeClaim points
// at a missing server until the registration timeout, then its finalizer
// treats the delete as done.
func TestLifecycle_ActionFailsServerRemoved(t *testing.T) {
	h := newLifecycleHarness(t)
	h.wait.took, h.wait.err = time.Minute, hcloud.ActionError{Code: "server_error", Message: "boot failed"}
	h.wait.then = func() { clear(h.fsc.servers) }
	h.reconcile(t)
	if got := h.providerID(t); got != instance.FormatProviderID(100) {
		t.Fatalf("provider ID %q after a failed action, want server 100 recorded", got)
	}
	h.runToEnd(t)
	if h.fsc.nextID != 101 {
		t.Fatalf("created %d servers, want 1", h.fsc.nextID-100)
	}
}

// The caller's context is cancelled during the wait, so the launch's status
// patch fails too. The next reconcile, on a fresh context, must adopt the
// server rather than create a second one.
func TestLifecycle_CancelledWaitAdoptedOnNextReconcile(t *testing.T) {
	h := newLifecycleHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.wait.took, h.wait.err, h.wait.then = time.Minute, context.Canceled, cancel
	h.reconcileWith(t, ctx)
	if got := h.providerID(t); got != "" {
		t.Fatalf("provider ID %q persisted through a cancelled context; the test needs the patch to fail", got)
	}
	h.wait.took, h.wait.err, h.wait.then = 0, nil, nil
	h.reconcile(t)
	if got := h.providerID(t); got != instance.FormatProviderID(100) || len(h.fsc.servers) != 1 {
		t.Fatalf("provider ID %q with %d servers, want server 100 adopted alone", got, len(h.fsc.servers))
	}
	h.runToEnd(t)
}
