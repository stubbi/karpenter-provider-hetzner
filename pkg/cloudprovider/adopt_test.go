package cloudprovider_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/cloudprovider"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/imagefamily"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instancetype"
)

// Tests for a server Create adopts from an earlier attempt for the NodeClaim
// (#145), and for adopting instead of failing a launch on capacity (#146).

// twoLocationType is a server type priced the same in fsn1 and nbg1.
func twoLocationType(name string, cores int, memoryGB float32, price string) *hcloud.ServerType {
	return &hcloud.ServerType{
		Name: name, Cores: cores, Memory: memoryGB, Disk: 40 * cores,
		Architecture: hcloud.ArchitectureX86, CPUType: hcloud.CPUTypeShared,
		Pricings: []hcloud.ServerTypeLocationPricing{
			{Location: &hcloud.Location{Name: "fsn1"}, Hourly: hcloud.Price{Net: price}, Monthly: hcloud.Price{Net: "1"}},
			{Location: &hcloud.Location{Name: "nbg1"}, Hourly: hcloud.Price{Net: price}, Monthly: hcloud.Price{Net: "1"}},
		},
	}
}

// adoptNodeClass launches x86 from status in fsn1 and nbg1. Its kubelet
// reservations make allocatable differ from capacity, so a NodeClaim described
// by the wrong type shows in both.
func adoptNodeClass() *apiv1.HCloudNodeClass {
	nc := withResolvedImages(baselineNodeClass(),
		apiv1.ResolvedImage{Architecture: string(hcloud.ArchitectureX86), ImageID: 42})
	nc.Spec.Locations = []string{"fsn1", "nbg1"}
	nc.Spec.NetworkID = 0 // the fake servers carry no private network
	nc.Spec.UserData = "#cloud-config v1"
	nc.Spec.Kubelet = &apiv1.KubeletConfiguration{
		KubeReserved: map[string]apiv1.ReservedQuantity{"cpu": "200m", "memory": "512Mi"},
	}
	return nc
}

func adoptTypes() []*hcloud.ServerType {
	return []*hcloud.ServerType{
		twoLocationType("cx22", 2, 4, "0.0070"),
		twoLocationType("cx32", 4, 8, "0.0110"),
	}
}

// process is one controller process: a CloudProvider with its own in-memory
// caches over the shared hcloud project fsc, as after a restart or a leader
// handover.
func process(t *testing.T, nc *apiv1.HCloudNodeClass, sc instance.ServerClient) (*cloudprovider.CloudProvider, *instancetype.Provider) {
	t.Helper()
	_ = apiv1.SchemeBuilder.AddToScheme(scheme.Scheme)
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc.DeepCopy()).Build()
	types := instancetype.NewProvider(&fakeServerTypeClient{types: adoptTypes()})
	return cloudprovider.NewCloudProvider(kube, instance.NewProvider(sc, "test-cluster"), types,
		imagefamily.NewProvider(&fakeImageClient{})), types
}

// wantDescribes fails unless created describes a server of instance type it
// in location: type and zone labels, capacity and allocatable, as the NodeClass
// catalogue lists them.
func wantDescribes(t *testing.T, created *karpv1.NodeClaim, it, location string) {
	t.Helper()
	if got := created.Labels[corev1.LabelInstanceTypeStable]; got != it {
		t.Errorf("%s = %s, want %s", corev1.LabelInstanceTypeStable, got, it)
	}
	if got := created.Labels[corev1.LabelTopologyZone]; got != location {
		t.Errorf("%s = %s, want %s", corev1.LabelTopologyZone, got, location)
	}
	if got := created.Labels[apiv1.LabelServerFamily]; got != it[:2] {
		t.Errorf("%s = %s, want %s", apiv1.LabelServerFamily, got, it[:2])
	}
	var want *karpcp.InstanceType
	all, err := instancetype.NewProvider(&fakeServerTypeClient{types: adoptTypes()}).List(context.Background(), adoptNodeClass())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range all {
		if x.Name == it {
			want = x
		}
	}
	if want == nil {
		t.Fatalf("no %s in the catalogue", it)
	}
	if !equality.Semantic.DeepEqual(created.Status.Capacity, want.Capacity) {
		t.Errorf("capacity %v, want %s's %v", created.Status.Capacity, it, want.Capacity)
	}
	if !equality.Semantic.DeepEqual(created.Status.Allocatable, want.Allocatable()) {
		t.Errorf("allocatable %v, want %s's %v", created.Status.Allocatable, it, want.Allocatable())
	}
}

// onlyServer returns the project's single server.
func onlyServer(t *testing.T, fsc *fakeServerClient) *hcloud.Server {
	t.Helper()
	if len(fsc.servers) != 1 {
		t.Fatalf("%d servers, want exactly one", len(fsc.servers))
	}
	for _, s := range fsc.servers {
		return s
	}
	return nil
}

// Process A has quarantined cx22 everywhere and cx32 in fsn1 after stockouts, so
// it creates cx32 in nbg1, and is replaced before the provider ID is stored.
// Process B starts with an empty unavailable cache, selects cx22, and adopts
// A's server: the NodeClaim must describe that server, not B's selection.
func TestCreate_AdoptedServerIsDescribedByItself(t *testing.T) {
	fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}}
	cpA, typesA := process(t, adoptNodeClass(), fsc)
	typesA.MarkUnavailable("cx22", "fsn1")
	typesA.MarkUnavailable("cx22", "nbg1")
	typesA.MarkUnavailable("cx32", "fsn1")
	if _, err := cpA.Create(context.Background(), createNodeClaim()); err != nil {
		t.Fatal(err)
	}
	if s := onlyServer(t, fsc); s.ServerType.Name != "cx32" || s.Location.Name != "nbg1" {
		t.Fatalf("A created %s in %s, want cx32 in nbg1", s.ServerType.Name, s.Location.Name)
	}

	cpB, _ := process(t, adoptNodeClass(), fsc)
	created, err := cpB.Create(context.Background(), createNodeClaim())
	if err != nil {
		t.Fatal(err)
	}
	onlyServer(t, fsc)
	wantDescribes(t, created, "cx32", "nbg1")
	if reason, err := cpB.IsDrifted(context.Background(), created); err != nil || reason != "" {
		t.Errorf("IsDrifted = %q, %v, want no drift", reason, err)
	}
}

// The NodeClass is edited between the attempts: the adopted server booted with
// the old userData, so its NodeClaim records the old hash and NodeClass drift
// replaces it.
func TestCreate_AdoptedServerKeepsTheHashItWasBuiltWith(t *testing.T) {
	old, edited := adoptNodeClass(), adoptNodeClass()
	edited.Spec.UserData = "#cloud-config v2"
	fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}}
	cpA, _ := process(t, old, fsc)
	if _, err := cpA.Create(context.Background(), createNodeClaim()); err != nil {
		t.Fatal(err)
	}
	cpB, _ := process(t, edited, fsc)
	created, err := cpB.Create(context.Background(), createNodeClaim())
	if err != nil {
		t.Fatal(err)
	}
	onlyServer(t, fsc)
	if got := created.Annotations[apiv1.AnnotationNodeClassHash]; got != old.Hash() {
		t.Errorf("the NodeClaim records hash %s, want %s, the hash of the userData the server booted with", got, old.Hash())
	}
	if reason, err := cpB.IsDrifted(context.Background(), created); err != nil || reason != cloudprovider.DriftNodeClass {
		t.Errorf("IsDrifted = %q, %v, want %s", reason, err, cloudprovider.DriftNodeClass)
	}
}

// ownServer is a server of this cluster for the NodeClaim "claim", as a
// provider release before servers carried the NodeClass hash created it.
func ownServer(serverType *hcloud.ServerType, location string) *hcloud.Server {
	return &hcloud.Server{ID: 7, Name: "claim", ServerType: serverType, Location: &hcloud.Location{Name: location},
		Labels: map[string]string{
			apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy,
			apiv1.ServerLabelCluster:   "test-cluster",
			apiv1.ServerLabelNodeClaim: "claim",
		}}
}

// A server without a hash of the current scheme says nothing about the spec it
// booted with. Its NodeClaim records NodeClassHashUnknown, so NodeClass drift
// replaces it once instead of presenting it as built from the current spec.
func TestCreate_AdoptedServerWithoutCurrentHash(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no hash label (an older release)": nil,
		"another hashing scheme": {
			apiv1.ServerLabelNodeClassHash:        adoptNodeClass().Hash(),
			apiv1.ServerLabelNodeClassHashVersion: "v0",
		},
		"a hash without its version": {apiv1.ServerLabelNodeClassHash: adoptNodeClass().Hash()},
	} {
		t.Run(name, func(t *testing.T) {
			s := ownServer(adoptTypes()[0], "nbg1")
			for k, v := range labels {
				s.Labels[k] = v
			}
			fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{s.ID: s}}
			cp, _ := process(t, adoptNodeClass(), fsc)
			created, err := cp.Create(context.Background(), createNodeClaim())
			if err != nil {
				t.Fatal(err)
			}
			onlyServer(t, fsc)
			if got := created.Annotations[apiv1.AnnotationNodeClassHash]; got != apiv1.NodeClassHashUnknown {
				t.Errorf("hash %q, want %q", got, apiv1.NodeClassHashUnknown)
			}
			if got := created.Annotations[apiv1.AnnotationNodeClassHashVersion]; got != apiv1.NodeClassHashVersion {
				t.Errorf("hash version %q, want %q so the hash controller leaves it", got, apiv1.NodeClassHashVersion)
			}
			if reason, err := cp.IsDrifted(context.Background(), created); err != nil || reason != cloudprovider.DriftNodeClass {
				t.Errorf("IsDrifted = %q, %v, want %s", reason, err, cloudprovider.DriftNodeClass)
			}
		})
	}
}

// A server whose offering the NodeClass no longer has, or that the NodeClaim's
// requirements do not allow, is neither adopted nor deleted, and no second
// server is created: the launch fails with a CreateError, which core retries
// until its launch timeout, and the orphan sweep reclaims the server.
func TestCreate_IncompatibleAdoptedServerIsNotAdopted(t *testing.T) {
	for name, tc := range map[string]struct {
		server *hcloud.Server
		claim  func(*karpv1.NodeClaim)
	}{
		"location no longer in the NodeClass": {ownServer(adoptTypes()[0], "hel1"), nil},
		"server type hcloud no longer prices": {ownServer(&hcloud.ServerType{Name: "cx99"}, "nbg1"), nil},
		"server type the NodeClaim does not allow": {ownServer(adoptTypes()[1], "nbg1"), func(c *karpv1.NodeClaim) {
			c.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn, Values: []string{"cx22"}}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{tc.server.ID: tc.server}}
			cp, _ := process(t, adoptNodeClass(), fsc)
			claim := createNodeClaim()
			if tc.claim != nil {
				tc.claim(claim)
			}
			created, err := cp.Create(context.Background(), claim)
			var ce *karpcp.CreateError
			if !errors.As(err, &ce) || ce.ConditionReason != cloudprovider.ReasonAdoptedServerNotInNodeClass {
				t.Fatalf("Create = %v, %v; want a CreateError with reason %s", created, err, cloudprovider.ReasonAdoptedServerNotInNodeClass)
			}
			if karpcp.IsInsufficientCapacityError(err) || karpcp.IsNodeClassNotReadyError(err) {
				t.Errorf("err %v makes core delete the NodeClaim at once", err)
			}
			if s := onlyServer(t, fsc); s != tc.server {
				t.Errorf("the server was replaced")
			}
		})
	}
}

// Before failing a launch with an error on which core deletes the NodeClaim,
// Create looks for the NodeClaim's server, which an earlier attempt may have
// created without recording it (#146).
func TestCreate_AdoptsInsteadOfFailingTheLaunch(t *testing.T) {
	armOnly := func(nc *apiv1.HCloudNodeClass) {
		nc.Status.ResolvedImages = []apiv1.ResolvedImage{{Architecture: string(hcloud.ArchitectureARM), ImageID: 43}}
	}
	for name, tc := range map[string]struct {
		nodeClass  func(*apiv1.HCloudNodeClass)
		quarantine bool
	}{
		"every offering quarantined":     {quarantine: true},
		"no image for any eligible arch": {nodeClass: armOnly},
	} {
		t.Run(name, func(t *testing.T) {
			nc := adoptNodeClass()
			if tc.nodeClass != nil {
				tc.nodeClass(nc)
			}
			s := ownServer(adoptTypes()[1], "nbg1")
			s.Labels[apiv1.ServerLabelNodeClassHash] = nc.Hash()
			s.Labels[apiv1.ServerLabelNodeClassHashVersion] = apiv1.NodeClassHashVersion
			fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{s.ID: s}}
			cp, types := process(t, nc, fsc)
			if tc.quarantine {
				for _, it := range []string{"cx22", "cx32"} {
					for _, loc := range []string{"fsn1", "nbg1"} {
						types.MarkUnavailable(it, loc)
					}
				}
			}
			created, err := cp.Create(context.Background(), createNodeClaim())
			if err != nil {
				t.Fatalf("Create = %v, want server 7 adopted", err)
			}
			if created.Status.ProviderID != instance.FormatProviderID(7) {
				t.Errorf("provider ID %s, want server 7", created.Status.ProviderID)
			}
			onlyServer(t, fsc)
			wantDescribes(t, created, "cx32", "nbg1")
			if got := created.Annotations[apiv1.AnnotationNodeClassHash]; got != nc.Hash() {
				t.Errorf("hash %s, want the server's %s", got, nc.Hash())
			}
		})
	}
}

// The lookup before failing a launch decides between failing and adopting. A
// failed lookup must not count as "no server" (#146).
func TestCreate_EmptySelectionLookup(t *testing.T) {
	quarantineAll := func(types *instancetype.Provider) {
		for _, it := range []string{"cx22", "cx32"} {
			for _, loc := range []string{"fsn1", "nbg1"} {
				types.MarkUnavailable(it, loc)
			}
		}
	}
	t.Run("no server: insufficient capacity", func(t *testing.T) {
		fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}}
		cp, types := process(t, adoptNodeClass(), fsc)
		quarantineAll(types)
		if _, err := cp.Create(context.Background(), createNodeClaim()); !karpcp.IsInsufficientCapacityError(err) {
			t.Fatalf("err = %v, want insufficient capacity", err)
		}
		if fsc.listCalls != 1 {
			t.Errorf("%d list calls, want 1", fsc.listCalls)
		}
	})
	t.Run("the lookup fails: retryable, not a capacity error", func(t *testing.T) {
		fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{},
			listErr: hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "rate limit exceeded"}}
		cp, types := process(t, adoptNodeClass(), fsc)
		quarantineAll(types)
		_, err := cp.Create(context.Background(), createNodeClaim())
		if err == nil || karpcp.IsInsufficientCapacityError(err) || karpcp.IsNodeClassNotReadyError(err) {
			t.Fatalf("err = %v, want a plain error: core must not delete a NodeClaim whose server may exist", err)
		}
		if !hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
			t.Errorf("err = %v, want the lookup error in the chain", err)
		}
	})
	t.Run("the caller is cancelled: retryable, not a capacity error", func(t *testing.T) {
		fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}, listErr: context.Canceled}
		cp, types := process(t, adoptNodeClass(), fsc)
		quarantineAll(types)
		_, err := cp.Create(context.Background(), createNodeClaim())
		if err == nil || karpcp.IsInsufficientCapacityError(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want a plain error carrying context.Canceled", err)
		}
	})
}

// The re-sent POST of #146 through the whole Create: the capacity error answers
// a POST whose first copy created the server, so Create adopts it, described by
// itself.
func TestCreate_CapacityErrorOnResentPostAdopts(t *testing.T) {
	fsc := &fakeServerClient{servers: map[int64]*hcloud.Server{}}
	cp, _ := process(t, adoptNodeClass(), resentPost{fsc})
	created, err := cp.Create(context.Background(), createNodeClaim())
	if err != nil {
		t.Fatalf("Create = %v, want the server created for the NodeClaim", err)
	}
	s := onlyServer(t, fsc)
	if created.Status.ProviderID != instance.FormatProviderID(s.ID) {
		t.Errorf("provider ID %s, want server %d", created.Status.ProviderID, s.ID)
	}
	wantDescribes(t, created, s.ServerType.Name, s.Location.Name)
}

// resentPost stands for a POST whose response timed out: hcloud created the
// server for the first copy, and hcloud-go re-sent the request, which meets the
// stockout that server caused (hcloud checking stock before the name).
type resentPost struct{ *fakeServerClient }

func (r resentPost) Create(ctx context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
	if _, _, err := r.fakeServerClient.Create(ctx, opts); err != nil {
		return hcloud.ServerCreateResult{}, nil, err
	}
	return hcloud.ServerCreateResult{}, nil, hcloud.Error{
		Code: hcloud.ErrorCodeResourceUnavailable, Message: "server type " + opts.ServerType.Name + " is unavailable in " + opts.Location.Name}
}
