package cloudprovider_test

import (
	"context"
	"slices"
	"testing"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
)

// Regression tests for the zone contract in #141: topology.kubernetes.io/zone is the
// Hetzner location name (hel1), never the legacy datacenter name (hel1-dc2) that
// hcloud-ccm sets by default (docs/ccm-zone-label.md). Offerings, Create,
// Get and List must all agree with that, and a constraint written against
// datacenter names must not be translated into a location behind the user's back.

// zoneType is priced in nbg1 and hel1, with nbg1 cheaper so a launch in hel1 can only
// come from a zone constraint.
func zoneType() *hcloud.ServerType {
	return &hcloud.ServerType{
		Name: "cx43", Cores: 8, Memory: 16, Disk: 160,
		Architecture: hcloud.ArchitectureX86, CPUType: hcloud.CPUTypeShared,
		Pricings: []hcloud.ServerTypeLocationPricing{
			{Location: &hcloud.Location{Name: "nbg1", NetworkZone: hcloud.NetworkZoneEUCentral}, Hourly: hcloud.Price{Net: "0.0300"}},
			{Location: &hcloud.Location{Name: "hel1", NetworkZone: hcloud.NetworkZoneEUCentral}, Hourly: hcloud.Price{Net: "0.0500"}},
		},
	}
}

func zoneNodeClass() *apiv1.HCloudNodeClass {
	nc := baselineNodeClass()
	nc.Spec.Locations = []string{"nbg1", "hel1"}
	return nc
}

// TestGetInstanceTypes_ZoneIsLocationName pins the offering side: each offering's zone
// is exactly the location name, not a datacenter or the network zone. Core prices a
// running node by looking its zone label up in these offerings, so a value the CCM
// cannot also produce leaves the node priced at zero.
func TestGetInstanceTypes_ZoneIsLocationName(t *testing.T) {
	cp, _, _ := buildCPWithTypes(t, zoneNodeClass(), []*hcloud.ServerType{zoneType()})
	its, err := cp.GetInstanceTypes(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var zones []string
	for _, it := range its {
		for _, o := range it.Offerings {
			// Every value, not Zone(): Zone() returns one, which would hide an alias.
			zones = append(zones, o.Requirements.Get(corev1.LabelTopologyZone).Values()...)
		}
	}
	if !slices.Equal(zones, []string{"nbg1", "hel1"}) {
		t.Errorf("offering zones = %v, want [nbg1 hel1]", zones)
	}
}

// TestCreate_ZoneConstraints covers the constraints existing pools and volumes carry
// into Create. A datacenter value matches no offering. Mapping hel1-dc2 onto hel1 would
// launch a node for pods that require hel1-dc2, which the Node satisfies only if the CCM
// writes the legacy label the supported setup turns off. Listing it as a second zone
// value on the offering would make core count hel1 and hel1-dc2 as separate topology
// domains. A pool listing both forms during a migration launches in the location.
// csi.hetzner.cloud/location is the key on PVs from the hcloud CSI driver and
// normalizes onto the zone.
func TestCreate_ZoneConstraints(t *testing.T) {
	for _, tc := range []struct {
		name         string
		req          karpv1.NodeSelectorRequirementWithMinValues
		wantLocation string // "" = no server, InsufficientCapacity
	}{
		{"datacenter only", karpv1.NodeSelectorRequirementWithMinValues{
			Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"hel1-dc2"},
		}, ""},
		{"datacenter and location", karpv1.NodeSelectorRequirementWithMinValues{
			Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"hel1-dc2", "hel1"},
		}, "hel1"},
		{"datacenter excluded", karpv1.NodeSelectorRequirementWithMinValues{
			Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"nbg1-dc3"},
		}, "nbg1"},
		{"csi location", karpv1.NodeSelectorRequirementWithMinValues{
			Key: apiv1.LabelCSILocation, Operator: corev1.NodeSelectorOpIn, Values: []string{"hel1"},
		}, "hel1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp, fsc, _ := buildCPWithTypes(t, zoneNodeClass(), []*hcloud.ServerType{zoneType()})
			claim := createNodeClaim()
			claim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{tc.req}

			created, err := cp.Create(context.Background(), claim)
			if tc.wantLocation == "" {
				if !karpcp.IsInsufficientCapacityError(err) {
					t.Fatalf("Create error = %v, want InsufficientCapacity", err)
				}
				if len(fsc.servers) != 0 {
					t.Errorf("created %d servers, want none", len(fsc.servers))
				}
				return
			}
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if fsc.lastOpts.Location == nil {
				t.Fatal("no location recorded on create")
			}
			if got := fsc.lastOpts.Location.Name; got != tc.wantLocation {
				t.Errorf("launched in %q, want %q", got, tc.wantLocation)
			}
			if got := created.Labels[corev1.LabelTopologyZone]; got != tc.wantLocation {
				t.Errorf("NodeClaim zone = %q, want %q", got, tc.wantLocation)
			}
		})
	}
}

// TestGetList_ReportNoOtherZone pins Get and List. Core reads only the provider ID from
// them today, so they carry no zone; if one is added it must be the server's location.
func TestGetList_ReportNoOtherZone(t *testing.T) {
	cp, fsc, _ := buildCPWithTypes(t, zoneNodeClass(), []*hcloud.ServerType{zoneType()})
	fsc.servers[7] = &hcloud.Server{
		ID:         7,
		ServerType: zoneType(),
		Location:   &hcloud.Location{Name: "hel1", NetworkZone: hcloud.NetworkZoneEUCentral},
		Labels:     map[string]string{apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy, apiv1.ServerLabelCluster: "test-cluster"},
	}
	got, err := cp.Get(context.Background(), instance.FormatProviderID(7))
	if err != nil {
		t.Fatal(err)
	}
	list, err := cp.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("List returned %d NodeClaims, want 1", len(list))
	}
	for name, nc := range map[string]*karpv1.NodeClaim{"Get": got, "List": list[0]} {
		if zone, ok := nc.Labels[corev1.LabelTopologyZone]; ok && zone != "hel1" {
			t.Errorf("%s: zone = %q, want hel1 or unset", name, zone)
		}
	}
}
