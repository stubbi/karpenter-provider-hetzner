package pricehealth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/go-logr/zapr"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
)

const testNodePool = "default"

// fakeCloudProvider answers GetInstanceTypes per NodePool, the way the real
// provider does: each pool sees only its NodeClass's locations. Other methods are
// not called by the controller and panic through the nil embedded interface.
type fakeCloudProvider struct {
	karpcp.CloudProvider
	byNodePool map[string][]*karpcp.InstanceType
	err        error
	asked      []string
}

func (f *fakeCloudProvider) GetInstanceTypes(_ context.Context, np *karpv1.NodePool) ([]*karpcp.InstanceType, error) {
	f.asked = append(f.asked, np.Name)
	if f.err != nil {
		return nil, f.err
	}
	return f.byNodePool[np.Name], nil
}

func (f *fakeCloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&apiv1.HCloudNodeClass{}}
}

// offering is one priced offering in zone, the shape this provider builds.
func offering(zone string, price float64) *karpcp.Offering {
	return &karpcp.Offering{
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone),
		),
		Price:     price,
		Available: true,
	}
}

// catalogue is cx43 with the given offerings, for the default NodePool.
func catalogue(offerings ...*karpcp.Offering) map[string][]*karpcp.InstanceType {
	return map[string][]*karpcp.InstanceType{testNodePool: {{Name: "cx43", Offerings: offerings}}}
}

func nbg1Catalogue() map[string][]*karpcp.InstanceType {
	return catalogue(offering("nbg1", 0.0242))
}

func nodePool(name string) *karpv1.NodePool {
	np := &karpv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
	np.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{Group: apiv1.Group, Kind: "HCloudNodeClass", Name: "default"}
	return np
}

// node is a registered Karpenter node with the labels core prices from.
func node(name, instanceType, zone string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		karpv1.NodePoolLabelKey:        testNodePool,
		karpv1.NodeRegisteredLabelKey:  "true",
		corev1.LabelInstanceTypeStable: instanceType,
		corev1.LabelTopologyZone:       zone,
		karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
	}}}
}

var testNow = time.Unix(1_800_000_000, 0)

func newController(cp *fakeCloudProvider, objs ...client.Object) *Controller {
	_ = apiv1.SchemeBuilder.AddToScheme(scheme.Scheme)
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	return NewController(kube, cp, func() time.Time { return testNow })
}

// withPool is newController over the default NodePool, the given catalogue and nodes.
func withPool(types map[string][]*karpcp.InstanceType, nodes ...client.Object) *Controller {
	return newController(&fakeCloudProvider{byNodePool: types}, append([]client.Object{nodePool(testNodePool)}, nodes...)...)
}

func scan(t *testing.T, c *Controller) []unpricedNode {
	t.Helper()
	unresolved, err := c.scan(context.Background())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return unresolved
}

// gauge returns a series of a gauge family, matched on its label values.
func gauge(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := crmetrics.Registry.(prometheus.Gatherer).Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					continue series
				}
			}
			return m.GetGauge().GetValue()
		}
	}
	t.Fatalf("no %s series with labels %v", name, labels)
	return 0
}

func jsonLogger(buf *bytes.Buffer) context.Context {
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(buf), zapcore.DebugLevel)
	return logf.IntoContext(context.Background(), zapr.NewLogger(zap.New(core)))
}

// TestScan_Reasons covers each way a registered node fails core's lookup, and the
// healthy case. The datacenter zone is the CCM default.
func TestScan_Reasons(t *testing.T) {
	withoutLabel := func(key string) *corev1.Node {
		n := node("worker", "cx43", "nbg1")
		delete(n.Labels, key)
		return n
	}
	for _, tc := range []struct {
		name  string
		types map[string][]*karpcp.InstanceType
		node  *corev1.Node
		want  string // "" = prices
	}{
		{"location zone", nbg1Catalogue(), node("worker", "cx43", "nbg1"), ""},
		{"datacenter zone", nbg1Catalogue(), node("worker", "cx43", "nbg1-dc3"), reasonOfferingUnresolved},
		// Core asks per NodePool, filtered to the NodeClass's locations; a global
		// catalogue would price this node and hide the failure.
		{"zone outside the pool's catalogue", nbg1Catalogue(), node("worker", "cx43", "fsn1"), reasonOfferingUnresolved},
		{"zero-priced offering", catalogue(offering("nbg1", 0)), node("worker", "cx43", "nbg1"), reasonOfferingUnresolved},
		{"unknown instance type", nbg1Catalogue(), node("worker", "cx99", "nbg1"), reasonInstanceTypeUnknown},
		{"no zone label", nbg1Catalogue(), withoutLabel(corev1.LabelTopologyZone), reasonLabelMissing},
		{"no capacity-type label", nbg1Catalogue(), withoutLabel(karpv1.CapacityTypeLabelKey), reasonLabelMissing},
		{"no instance-type label", nbg1Catalogue(), withoutLabel(corev1.LabelInstanceTypeStable), reasonLabelMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scan(t, withPool(tc.types, tc.node))
			switch {
			case tc.want == "" && len(got) != 0:
				t.Errorf("flagged a node core can price: %v", got)
			case tc.want != "" && (len(got) != 1 || got[0].Reason != tc.want):
				t.Errorf("got %v, want one node with reason %s", got, tc.want)
			}
		})
	}
}

// TestScan_SkipsNodesCoreDoesNotPrice covers nodes outside the scan: not
// Karpenter's, not registered yet (core prices those from the NodeClaim), and in
// another provider's NodePool.
func TestScan_SkipsNodesCoreDoesNotPrice(t *testing.T) {
	controlPlane := node("master", "cx43", "nbg1-dc3")
	delete(controlPlane.Labels, karpv1.NodePoolLabelKey)
	unregistered := node("joining", "cx43", "")
	delete(unregistered.Labels, karpv1.NodeRegisteredLabelKey)
	foreignPool := &karpv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "foreign"}}
	foreignPool.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{Group: "karpenter.k8s.aws", Kind: "EC2NodeClass", Name: "default"}
	foreign := node("aws", "m5.large", "us-east-1a")
	foreign.Labels[karpv1.NodePoolLabelKey] = "foreign"

	cp := &fakeCloudProvider{byNodePool: nbg1Catalogue()}
	c := newController(cp, nodePool(testNodePool), foreignPool, controlPlane, unregistered, foreign)
	if got := scan(t, c); len(got) != 0 {
		t.Errorf("flagged nodes core does not price: %v", got)
	}
	if len(cp.asked) != 1 || cp.asked[0] != testNodePool {
		t.Errorf("catalogue requested for %v, want only [%s]", cp.asked, testNodePool)
	}
}

// TestScan_SkipsPoolsCoreSkips: core does not price nodes of a pool whose
// overlays are not evaluated yet or that has no instance types, so neither does
// the scan, and neither case fails it.
func TestScan_SkipsPoolsCoreSkips(t *testing.T) {
	for name, cp := range map[string]*fakeCloudProvider{
		"unevaluated overlays": {err: fmt.Errorf("applying nodeoverlays, %w", karpcp.NewUnevaluatedNodePoolError(testNodePool))},
		"no instance types":    {byNodePool: map[string][]*karpcp.InstanceType{}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newController(cp, nodePool(testNodePool), node("worker", "cx43", "nbg1-dc3"))
			if got := scan(t, c); len(got) != 0 {
				t.Errorf("flagged a node core does not price: %v", got)
			}
		})
	}
}

// TestReconcile_PublishesEveryReason: each reason is set on every scan, including
// zero, so the gauge falls back once the cause is fixed. The timestamp moves.
func TestReconcile_PublishesEveryReason(t *testing.T) {
	c := withPool(nbg1Catalogue(), node("a", "cx43", "nbg1-dc3"), node("b", "cx43", "nbg1-dc3"))
	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	const name = "karpenter_hetzner_nodes_price_unresolved"
	if got := gauge(t, name, map[string]string{"reason": reasonOfferingUnresolved}); got != 2 {
		t.Errorf("%s{reason=%s} = %v, want 2", name, reasonOfferingUnresolved, got)
	}
	if got := gauge(t, name, map[string]string{"reason": reasonLabelMissing}); got != 0 {
		t.Errorf("%s{reason=%s} = %v, want 0", name, reasonLabelMissing, got)
	}
	if got := gauge(t, "karpenter_hetzner_price_health_last_success_timestamp_seconds", nil); got != float64(testNow.Unix()) {
		t.Errorf("last success = %v, want %d", got, testNow.Unix())
	}

	if _, err := withPool(nbg1Catalogue(), node("a", "cx43", "nbg1")).Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gauge(t, name, map[string]string{"reason": reasonOfferingUnresolved}); got != 0 {
		t.Errorf("%s{reason=%s} = %v after the fix, want 0", name, reasonOfferingUnresolved, got)
	}
}

// TestReconcile_FailedScanIsNotFresh: a catalogue error must not read as a
// healthy fleet. The gauge and the timestamp keep their last values, so the
// timestamp ages, and the scan keeps its cadence.
func TestReconcile_FailedScanIsNotFresh(t *testing.T) {
	ok := withPool(nbg1Catalogue(), node("a", "cx43", "nbg1-dc3"))
	if _, err := ok.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	const ts = "karpenter_hetzner_price_health_last_success_timestamp_seconds"
	before := gauge(t, ts, nil)

	failing := newController(&fakeCloudProvider{err: errors.New("hcloud unavailable")}, nodePool(testNodePool), node("a", "cx43", "nbg1"))
	failing.now = func() time.Time { return testNow.Add(time.Hour) }
	res, err := failing.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("a failed scan must not fail the reconcile: %v", err)
	}
	if res.RequeueAfter != interval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, interval)
	}
	if got := gauge(t, ts, nil); got != before {
		t.Errorf("last success moved to %v on a failed scan, want %v", got, before)
	}
	if got := gauge(t, "karpenter_hetzner_nodes_price_unresolved", map[string]string{"reason": reasonOfferingUnresolved}); got != 1 {
		t.Errorf("gauge = %v after a failed scan, want the last value 1", got)
	}
}

// TestReconcile_LogNamesTheCause: the logger encodes by reflection, so the fields
// have to render, and the reason has to be among them.
func TestReconcile_LogNamesTheCause(t *testing.T) {
	var buf bytes.Buffer
	c := withPool(nbg1Catalogue(), node("worker-abc", "cx43", "nbg1-dc3"))
	if _, err := c.Reconcile(jsonLogger(&buf)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"worker-abc", "cx43", "nbg1-dc3", "on-demand", reasonOfferingUnresolved} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Errorf("log does not name %q: %s", want, buf.String())
		}
	}
}

// TestReconcile_LogSampleIsCappedAndRotates: a fleet-wide cause names at most
// maxLoggedNodes per line, the count stays exact, and the next scan names others.
func TestReconcile_LogSampleIsCappedAndRotates(t *testing.T) {
	var nodes []client.Object
	for i := range maxLoggedNodes + 5 {
		nodes = append(nodes, node(fmt.Sprintf("worker-%02d", i), "cx43", "nbg1-dc3"))
	}
	c := withPool(nbg1Catalogue(), nodes...)

	var first, second bytes.Buffer
	if _, err := c.Reconcile(jsonLogger(&first)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(jsonLogger(&second)); err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(first.Bytes(), []byte(`"reason"`)); got != maxLoggedNodes {
		t.Errorf("named %d nodes, want %d", got, maxLoggedNodes)
	}
	if !bytes.Contains(first.Bytes(), []byte(fmt.Sprintf(`"count":%d`, maxLoggedNodes+5))) {
		t.Errorf("log does not carry the full count: %s", first.String())
	}
	if bytes.Contains(first.Bytes(), []byte("worker-10")) || !bytes.Contains(second.Bytes(), []byte("worker-10")) {
		t.Errorf("second scan did not move past the first sample:\nfirst:  %s\nsecond: %s", first.String(), second.String())
	}
}
