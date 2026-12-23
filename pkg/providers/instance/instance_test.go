package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
)

// mockActionWaiter is a fake ActionWaiter for testing.
type mockActionWaiter struct {
	waited int
	err    error
	// then, when set, runs before WaitFor returns, e.g. to remove the server.
	then func()
}

func (m *mockActionWaiter) WaitFor(_ context.Context, actions ...*hcloud.Action) error {
	m.waited += len(actions)
	if m.then != nil {
		m.then()
	}
	return m.err
}

// mockServerClient is a fake ServerClient for testing.
type mockServerClient struct {
	mu               sync.Mutex
	servers          map[int64]*hcloud.Server
	nextID           int64
	deleted          []int64
	lastListSelector string
	action           *hcloud.Action
	nextActions      []*hcloud.Action
	createErr        error
	deleteErr        error
	lastOpts         hcloud.ServerCreateOpts
	createCalls      int
	listCalls        int
	listErr          error
	// uniqueNames makes Create refuse a name already in use, as hcloud does.
	uniqueNames bool
	// pgs, when set, makes Create enforce spread-group capacity the way hcloud
	// does: a create into a full group fails with placement_error.
	pgs *mockPlacementGroupClient
}

func newMockServerClient() *mockServerClient {
	return &mockServerClient{
		servers: make(map[int64]*hcloud.Server),
		nextID:  100,
	}
}

func (m *mockServerClient) Create(_ context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastOpts = opts
	m.createCalls++
	if m.createErr != nil {
		return hcloud.ServerCreateResult{}, nil, m.createErr
	}
	if m.uniqueNames {
		for _, s := range m.servers {
			if s.Name == opts.Name {
				return hcloud.ServerCreateResult{}, nil, hcloud.Error{Code: hcloud.ErrorCodeUniquenessError, Message: "server name is already used"}
			}
		}
	}
	id := m.nextID
	if m.pgs != nil && opts.PlacementGroup != nil {
		if err := m.pgs.addServer(opts.PlacementGroup.ID, id); err != nil {
			return hcloud.ServerCreateResult{}, nil, err
		}
	}
	m.nextID++
	server := &hcloud.Server{ID: id, Name: opts.Name, Labels: opts.Labels, ServerType: opts.ServerType, Location: opts.Location}
	m.servers[id] = server
	return hcloud.ServerCreateResult{Server: server, Action: m.action, NextActions: m.nextActions}, nil, nil
}

func (m *mockServerClient) DeleteWithResult(_ context.Context, server *hcloud.Server) (*hcloud.ServerDeleteResult, *hcloud.Response, error) {
	if m.deleteErr != nil {
		return nil, nil, m.deleteErr
	}
	delete(m.servers, server.ID)
	m.deleted = append(m.deleted, server.ID)
	return &hcloud.ServerDeleteResult{}, nil, nil
}

func (m *mockServerClient) GetByID(_ context.Context, id int64) (*hcloud.Server, *hcloud.Response, error) {
	server, ok := m.servers[id]
	if !ok {
		return nil, nil, nil
	}
	return server, nil, nil
}

func (m *mockServerClient) AllWithOpts(_ context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastListSelector = opts.LabelSelector
	m.listCalls++
	if m.listErr != nil {
		return nil, m.listErr
	}
	result := make([]*hcloud.Server, 0, len(m.servers))
	for _, s := range m.servers {
		if matchesSelector(s.Labels, opts.LabelSelector) {
			result = append(result, s)
		}
	}
	return result, nil
}

func TestCreate_LabelsApplied(t *testing.T) {
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")

	server, _, err := p.Create(context.Background(), CreateOpts{
		Name:       "test-node",
		ServerType: "cx11",
		Location:   "nbg1",
		Image:      &hcloud.Image{ID: 1},
		NodeClaim:  "my-claim",
		NodePool:   "my-pool",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if server == nil {
		t.Fatal("expected server, got nil")
	}

	// Verify management labels.
	if server.Labels[apiv1.ServerLabelManagedBy] != apiv1.ServerValueManagedBy {
		t.Errorf("missing managed-by label, got %q", server.Labels[apiv1.ServerLabelManagedBy])
	}
	if server.Labels[apiv1.ServerLabelNodeClaim] != "my-claim" {
		t.Errorf("expected nodeclaim label 'my-claim', got %q", server.Labels[apiv1.ServerLabelNodeClaim])
	}
	if server.Labels[apiv1.ServerLabelNodePool] != "my-pool" {
		t.Errorf("expected nodepool label 'my-pool', got %q", server.Labels[apiv1.ServerLabelNodePool])
	}
	if server.Labels[apiv1.ServerLabelCluster] != "test-cluster" {
		t.Errorf("missing cluster label, got %q", server.Labels[apiv1.ServerLabelCluster])
	}
}

func TestCreate_CustomLabelsPreserved(t *testing.T) {
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")

	server, _, err := p.Create(context.Background(), CreateOpts{
		Name:       "test-node",
		ServerType: "cx11",
		Location:   "nbg1",
		Image:      &hcloud.Image{ID: 1},
		Labels:     map[string]string{"env": "prod"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if server.Labels["env"] != "prod" {
		t.Errorf("expected custom label env=prod, got %q", server.Labels["env"])
	}
}

// spec.labels can still carry a key the provider sets on NodeClasses admitted
// before the CEL rule (#147). The server gets the provider's value, and none at
// all for a key this create has nothing to set for, never the NodeClass's.
func TestCreate_ProviderLabelKeysInSpecLabelsIgnored(t *testing.T) {
	spec := map[string]string{"env": "prod"}
	for _, k := range apiv1.ProviderServerLabels {
		spec[k] = "from-spec"
	}
	for name, tc := range map[string]struct {
		nodePool string
		want     map[string]string // provider keys; absent means no label
	}{
		"with a node pool": {"my-pool", map[string]string{
			apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy, apiv1.ServerLabelCluster: "test-cluster",
			apiv1.ServerLabelNodeClaim: "my-claim", apiv1.ServerLabelNodePool: "my-pool"}},
		"without a node pool": {"", map[string]string{
			apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy, apiv1.ServerLabelCluster: "test-cluster",
			apiv1.ServerLabelNodeClaim: "my-claim"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewProvider(newMockServerClient(), "test-cluster")
			server, _, err := p.Create(context.Background(), CreateOpts{
				Name: "my-claim", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1},
				Labels: spec, NodeClaim: "my-claim", NodePool: tc.nodePool,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range apiv1.ProviderServerLabels {
				got, ok := server.Labels[k]
				if want, set := tc.want[k]; ok != set || got != want {
					t.Errorf("server label %s = %q (set: %v), want %q (set: %v)", k, got, ok, want, set)
				}
			}
			if server.Labels["env"] != "prod" {
				t.Errorf("user label env = %q, want prod", server.Labels["env"])
			}
		})
	}
}

// ownedServer is a server this provider (cluster "test-cluster") created.
func ownedServer(id int64, name string) *hcloud.Server {
	return &hcloud.Server{ID: id, Name: name, Labels: map[string]string{
		apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy,
		apiv1.ServerLabelCluster:   "test-cluster",
	}}
}

func TestDelete_RemovesServer(t *testing.T) {
	client := newMockServerClient()
	client.servers[42] = ownedServer(42, "node-42")
	p := NewProvider(client, "test-cluster")

	err := p.Delete(context.Background(), "hcloud://42")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := client.servers[42]; ok {
		t.Error("expected server to be deleted")
	}
}

func TestDelete_NotFoundReturnsNodeClaimNotFound(t *testing.T) {
	// Deleting a server that no longer exists must return a NodeClaimNotFoundError
	// (not nil). Karpenter's termination controller calls Delete each reconcile and
	// only removes the NodeClaim finalizer once Delete reports the instance is gone;
	// returning nil makes it requeue forever and leaks the NodeClaim.
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")

	err := p.Delete(context.Background(), "hcloud://999")
	if !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("expected NodeClaimNotFoundError for non-existent server, got: %v", err)
	}
}

func TestDelete_RaceDeletedReturnsNodeClaimNotFound(t *testing.T) {
	// The server exists at GetByID but is already gone by DeleteWithResult (e.g. a
	// concurrent delete in the Hetzner console). Delete must still surface a
	// NodeClaimNotFoundError so the NodeClaim can be finalized.
	client := newMockServerClient()
	client.servers[55] = ownedServer(55, "node-55")
	client.deleteErr = hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	p := NewProvider(client, "test-cluster")

	err := p.Delete(context.Background(), "hcloud://55")
	if !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("expected NodeClaimNotFoundError on delete race, got: %v", err)
	}
}

// TestDelete_RefusesServersItDoesNotOwn: one project holds every environment and the
// token can delete anything in it. A provider ID pointing at a static worker (Terraform
// labels it cluster=<name> but not karpenter.sh/*) or at another cluster's node must
// fail loudly, not delete, and not report NodeClaimNotFound (which would drop the claim).
func TestDelete_RefusesServersItDoesNotOwn(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"static worker": {"cluster": "test-cluster", "managed-by": "terraform"},
		"other cluster": {apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy, apiv1.ServerLabelCluster: "prod"},
	} {
		t.Run(name, func(t *testing.T) {
			client := newMockServerClient()
			client.servers[7] = &hcloud.Server{ID: 7, Name: "worker-07", Labels: labels}
			p := NewProvider(client, "test-cluster")

			err := p.Delete(context.Background(), "hcloud://7")
			if err == nil || karpcp.IsNodeClaimNotFoundError(err) {
				t.Fatalf("expected a plain refusal error, got: %v", err)
			}
			if _, ok := client.servers[7]; !ok || len(client.deleted) != 0 {
				t.Error("server was deleted")
			}
		})
	}
}

func TestGet_Found(t *testing.T) {
	client := newMockServerClient()
	client.servers[77] = &hcloud.Server{ID: 77, Name: "my-node"}
	p := NewProvider(client, "test-cluster")

	server, err := p.Get(context.Background(), "hcloud://77")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if server == nil {
		t.Fatal("expected server, got nil")
	}
	if server.ID != 77 {
		t.Errorf("expected ID=77, got %d", server.ID)
	}
}

func TestGet_NotFound(t *testing.T) {
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")

	server, err := p.Get(context.Background(), "hcloud://999")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if server != nil {
		t.Errorf("expected nil server for missing ID, got %+v", server)
	}
}

func TestList(t *testing.T) {
	client := newMockServerClient()
	client.servers[1] = ownedServer(1, "node-1")
	client.servers[2] = ownedServer(2, "node-2")
	client.servers[3] = &hcloud.Server{ID: 3, Name: "not-ours"}
	p := NewProvider(client, "test-cluster")

	servers, err := p.List(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(servers) != 2 {
		t.Errorf("expected 2 servers, got %d", len(servers))
	}
}

func TestParseProviderID_Valid(t *testing.T) {
	cases := []struct {
		input    string
		expected int64
	}{
		{"hcloud://123", 123},
		{"hcloud://999999", 999999},
		{"hcloud://1", 1},
	}
	for _, tc := range cases {
		id, err := ParseProviderID(tc.input)
		if err != nil {
			t.Errorf("ParseProviderID(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if id != tc.expected {
			t.Errorf("ParseProviderID(%q) = %d, want %d", tc.input, id, tc.expected)
		}
	}
}

func TestParseProviderID_Invalid(t *testing.T) {
	cases := []string{
		"123",
		"aws://123",
		"hcloud://abc",
		"hcloud://",
		"",
	}
	for _, tc := range cases {
		_, err := ParseProviderID(tc)
		if err == nil {
			t.Errorf("ParseProviderID(%q) expected error, got nil", tc)
		}
	}
}

func TestFormatProviderID(t *testing.T) {
	cases := []struct {
		id       int64
		expected string
	}{
		{123, "hcloud://123"},
		{1, "hcloud://1"},
		{999999, "hcloud://999999"},
	}
	for _, tc := range cases {
		got := FormatProviderID(tc.id)
		if got != tc.expected {
			t.Errorf("FormatProviderID(%d) = %q, want %q", tc.id, got, tc.expected)
		}
	}
}

func TestCreate_ClusterLabelApplied(t *testing.T) {
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")
	server, _, err := p.Create(context.Background(), CreateOpts{
		Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if server.Labels[apiv1.ServerLabelCluster] != "test-cluster" {
		t.Errorf("expected cluster label, got %q", server.Labels[apiv1.ServerLabelCluster])
	}
}

func TestList_ScopesByCluster(t *testing.T) {
	client := newMockServerClient()
	p := NewProvider(client, "test-cluster")
	if _, err := p.List(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(client.lastListSelector, apiv1.ServerLabelCluster+"=test-cluster") {
		t.Errorf("List selector %q does not scope by cluster", client.lastListSelector)
	}
	if !strings.Contains(client.lastListSelector, apiv1.ServerLabelManagedBy+"="+apiv1.ServerValueManagedBy) {
		t.Errorf("List selector %q missing managed-by", client.lastListSelector)
	}
}

func TestCreate_WaitsForActionsAndSetsPublicNet(t *testing.T) {
	client := newMockServerClient()
	client.action = &hcloud.Action{ID: 1}
	waiter := &mockActionWaiter{}
	p := NewProviderWithWaiter(client, "test-cluster", waiter)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1},
		EnablePublicIPv4: false, EnablePublicIPv6: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if waiter.waited == 0 {
		t.Error("expected the action waiter to be called")
	}
	if client.lastOpts.PublicNet == nil || client.lastOpts.PublicNet.EnableIPv4 {
		t.Error("expected public IPv4 to be disabled in create opts")
	}
	if !client.lastOpts.PublicNet.EnableIPv6 {
		t.Error("expected public IPv6 to default to enabled")
	}
}

func TestErrorCode(t *testing.T) {
	quota := hcloud.Error{Code: hcloud.ErrorCodeResourceLimitExceeded, Message: "shared core limit exceeded"}
	for want, err := range map[string]error{
		"resource_limit_exceeded": fmt.Errorf("creating server: %w", MapCreateError(quota, "cx22", "nbg1")), // through the CreateError wrapper
		"uniqueness_error":        fmt.Errorf("server %q: %w", "x", hcloud.Error{Code: hcloud.ErrorCodeUniquenessError}),
		"other":                   errors.New("boom"),
	} {
		if got := errorCode(err); got != want {
			t.Errorf("errorCode(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestCreate_MapsCapacityError(t *testing.T) {
	client := newMockServerClient()
	client.createErr = hcloud.Error{Code: hcloud.ErrorCodeResourceUnavailable}
	p := NewProvider(client, "test-cluster")
	_, _, err := p.Create(context.Background(), CreateOpts{Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}})
	if !karpcp.IsInsufficientCapacityError(err) {
		t.Errorf("expected InsufficientCapacityError, got %v", err)
	}
}

// waitFailures reads karpenter_hetzner_server_create_wait_failures_total for one
// reason. Tests compare deltas, since the registry is process-global.
func waitFailures(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := crmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != "karpenter_hetzner_server_create_wait_failures_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "reason" && l.GetValue() == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// A failed wait still returns the server hcloud accepted, so core records its
// provider ID and can delete it. An error here would leave it untracked once core
// deletes the NodeClaim for LaunchTimeout (#133). The wait is counted by why it
// ended, since it no longer counts as a create error.
func TestCreate_FailedWaitReturnsAcceptedServer(t *testing.T) {
	for reason, waitErr := range map[string]error{
		"timeout":  context.DeadlineExceeded,
		"canceled": context.Canceled,
		"failed":   hcloud.ActionError{Code: "server_error", Message: "create failed"},
		"error":    hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "polling actions"},
	} {
		client := newMockServerClient()
		client.action = &hcloud.Action{ID: 1}
		p := NewProviderWithWaiter(client, "test-cluster", &mockActionWaiter{err: waitErr})
		before := waitFailures(t, reason)
		server, _, err := p.Create(context.Background(), CreateOpts{Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}})
		if err != nil || server == nil || server.ID != 100 {
			t.Fatalf("%s: Create = (%v, %v), want the accepted server 100 and no error", reason, server, err)
		}
		if len(client.deleted) != 0 {
			t.Errorf("%s: deleted %v, want the accepted server left for core to manage", reason, client.deleted)
		}
		if got := waitFailures(t, reason); got != before+1 {
			t.Errorf("wait failures{reason=%s}: before=%v after=%v, want +1", reason, before, got)
		}
	}
}

// A failed create action after which hcloud has removed the server (a placement
// failure under a stockout) is a capacity error for the offering, not a server
// to record: recording it leaves the NodeClaim on a missing server until the
// registration timeout, instead of retrying elsewhere at once.
func TestCreate_FailedActionServerGoneIsCapacityError(t *testing.T) {
	for _, code := range []string{"resource_unavailable", "not_found"} {
		client := newMockServerClient()
		client.action = &hcloud.Action{ID: 1}
		waiter := &mockActionWaiter{
			err:  hcloud.ActionError{Code: code, Message: "create failed"},
			then: func() { clear(client.servers) },
		}
		p := NewProviderWithWaiter(client, "test-cluster", waiter)
		before := waitFailures(t, "failed")
		server, _, err := p.Create(context.Background(), CreateOpts{Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}})
		if server != nil {
			t.Fatalf("%s: Create returned server %d, want none: hcloud removed it", code, server.ID)
		}
		if !karpcp.IsInsufficientCapacityError(err) {
			t.Fatalf("%s: Create error = %v, want an insufficient capacity error", code, err)
		}
		if msg := err.Error(); strings.Contains(msg, "creating server") || !strings.Contains(msg, "hcloud removed the server") {
			t.Errorf("%s: error %q, want it to say hcloud removed the server, without the caller's \"creating server\" prefix", code, msg)
		}
		if st, loc, ok := QuarantineTarget(err); !ok || st != "cx22" || loc != "nbg1" {
			t.Errorf("%s: QuarantineTarget = (%q, %q, %v), want (cx22, nbg1, true)", code, st, loc, ok)
		}
		if got := waitFailures(t, "failed"); got != before+1 {
			t.Errorf("%s: wait failures{reason=failed}: before=%v after=%v, want +1", code, before, got)
		}
	}
}

func TestCreate_WaitsForNextActions(t *testing.T) {
	client := newMockServerClient()
	client.action = nil
	client.nextActions = []*hcloud.Action{{ID: 2}, {ID: 3}}
	waiter := &mockActionWaiter{}
	p := NewProviderWithWaiter(client, "test-cluster", waiter)
	if _, _, err := p.Create(context.Background(), CreateOpts{Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if waiter.waited != 2 {
		t.Errorf("expected 2 next-actions waited, got %d", waiter.waited)
	}
}

// ---------------------------------------------------------------------------
// mockPlacementGroupClient and placement group tests
// ---------------------------------------------------------------------------

type mockPlacementGroupClient struct {
	mu        sync.Mutex
	listCalls int
	getCalls  int
	groups    []*hcloud.PlacementGroup
	nextID    int64
	createErr error
	// recorded arguments for assertions
	lastListOpts   hcloud.PlacementGroupListOpts
	lastCreateOpts hcloud.PlacementGroupCreateOpts
	createCalls    int
}

func newMockPlacementGroupClient() *mockPlacementGroupClient {
	return &mockPlacementGroupClient{nextID: 200}
}

func (m *mockPlacementGroupClient) AllWithOpts(_ context.Context, opts hcloud.PlacementGroupListOpts) ([]*hcloud.PlacementGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	m.lastListOpts = opts
	var result []*hcloud.PlacementGroup
	for _, pg := range m.groups {
		if opts.Name != "" && pg.Name != opts.Name {
			continue
		}
		if opts.Type != "" && pg.Type != opts.Type {
			continue
		}
		if !matchesSelector(pg.Labels, opts.LabelSelector) {
			continue
		}
		cp := *pg
		cp.Servers = append([]int64(nil), pg.Servers...)
		result = append(result, &cp)
	}
	return result, nil
}

// matchesSelector evaluates an equality-only hcloud label selector ("a=b,c=d").
func matchesSelector(labels map[string]string, selector string) bool {
	if selector == "" {
		return true
	}
	for _, term := range strings.Split(selector, ",") {
		k, v, _ := strings.Cut(term, "=")
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func (m *mockPlacementGroupClient) GetByID(_ context.Context, id int64) (*hcloud.PlacementGroup, *hcloud.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	for _, pg := range m.groups {
		if pg.ID == id {
			cp := *pg
			cp.Servers = append([]int64(nil), pg.Servers...)
			return &cp, nil, nil
		}
	}
	return nil, nil, nil
}

// addServer records a server in a group, refusing it once the group holds
// spreadGroupMaxServers, as hcloud does.
func (m *mockPlacementGroupClient) addServer(groupID, serverID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pg := range m.groups {
		if pg.ID != groupID {
			continue
		}
		if len(pg.Servers) >= spreadGroupMaxServers {
			return hcloud.Error{Code: hcloud.ErrorCodePlacementError, Message: "placement group is full"}
		}
		pg.Servers = append(pg.Servers, serverID)
		return nil
	}
	return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "placement group not found"}
}

// checkReservedLabelPrefix mirrors the Hetzner API, which rejects label keys
// whose prefix is hetzner.cloud or ends in .hetzner.cloud
// ("labels: key contains a reserved prefix").
func checkReservedLabelPrefix(labels map[string]string) error {
	for k := range labels {
		prefix, _, found := strings.Cut(k, "/")
		if found && (prefix == "hetzner.cloud" || strings.HasSuffix(prefix, ".hetzner.cloud")) {
			return hcloud.Error{Code: hcloud.ErrorCodeInvalidInput, Message: "invalid input in field 'labels': key contains a reserved prefix: " + k}
		}
	}
	return nil
}

func (m *mockPlacementGroupClient) Create(_ context.Context, opts hcloud.PlacementGroupCreateOpts) (hcloud.PlacementGroupCreateResult, *hcloud.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCreateOpts = opts
	m.createCalls++
	if m.createErr != nil {
		return hcloud.PlacementGroupCreateResult{}, nil, m.createErr
	}
	if err := checkReservedLabelPrefix(opts.Labels); err != nil {
		return hcloud.PlacementGroupCreateResult{}, nil, err
	}
	for _, pg := range m.groups {
		if pg.Name == opts.Name {
			return hcloud.PlacementGroupCreateResult{}, nil, hcloud.Error{Code: hcloud.ErrorCodeUniquenessError, Message: "name is already used"}
		}
	}
	id := m.nextID
	m.nextID++
	pg := &hcloud.PlacementGroup{ID: id, Name: opts.Name, Type: opts.Type, Labels: opts.Labels}
	m.groups = append(m.groups, pg)
	return hcloud.PlacementGroupCreateResult{PlacementGroup: pg}, nil, nil
}

// TestCreate_SpreadStrategy_CreatesPG verifies that strategy "spread" (default)
// causes a placement group to be created and assigned to the server.
func TestCreate_SpreadStrategy_CreatesPG(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name:                   "n",
		ServerType:             "cx22",
		Location:               "nbg1",
		Image:                  &hcloud.Image{ID: 1},
		NodePool:               "my-pool",
		PlacementGroupStrategy: "spread",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// A placement group should have been created.
	if pgc.createCalls != 1 {
		t.Errorf("expected 1 PG create call, got %d", pgc.createCalls)
	}
	if pgc.lastCreateOpts.Name != "karpenter-test-cluster-my-pool" {
		t.Errorf("expected PG name %q, got %q", "karpenter-test-cluster-my-pool", pgc.lastCreateOpts.Name)
	}
	if pgc.lastCreateOpts.Type != hcloud.PlacementGroupTypeSpread {
		t.Errorf("expected spread type, got %q", pgc.lastCreateOpts.Type)
	}
	// The server create opts must include the placement group.
	if sc.lastOpts.PlacementGroup == nil {
		t.Error("expected PlacementGroup to be set on server create opts")
	}
}

// TestCreate_SpreadStrategy_EmptyStrategy_CreatesPG verifies that an empty
// strategy (the kubebuilder default "spread") also creates a placement group.
func TestCreate_SpreadStrategy_EmptyStrategy_CreatesPG(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name:       "n",
		ServerType: "cx22",
		Location:   "nbg1",
		Image:      &hcloud.Image{ID: 1},
		NodePool:   "pool-a",
		// PlacementGroupStrategy intentionally left empty -> treated as spread
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sc.lastOpts.PlacementGroup == nil {
		t.Error("expected PlacementGroup to be set on server create opts when strategy is empty")
	}
}

// TestCreate_NoneStrategy_NoPG verifies that strategy "none" does NOT create or
// assign a placement group.
func TestCreate_NoneStrategy_NoPG(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name:                   "n",
		ServerType:             "cx22",
		Location:               "nbg1",
		Image:                  &hcloud.Image{ID: 1},
		NodePool:               "my-pool",
		PlacementGroupStrategy: "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pgc.createCalls != 0 {
		t.Errorf("expected 0 PG create calls for strategy=none, got %d", pgc.createCalls)
	}
	if sc.lastOpts.PlacementGroup != nil {
		t.Error("expected no PlacementGroup on server create opts when strategy=none")
	}
}

// TestCreate_SpreadStrategy_ReusesPG verifies that when a placement group with
// the expected name already exists, Create reuses it without calling create.
func TestCreate_SpreadStrategy_ReusesPG(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	// Pre-seed an existing placement group with the expected name.
	existingID := int64(999)
	pgc.groups = []*hcloud.PlacementGroup{
		{ID: existingID, Name: "karpenter-test-cluster-my-pool", Type: hcloud.PlacementGroupTypeSpread},
	}
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name:                   "n",
		ServerType:             "cx22",
		Location:               "nbg1",
		Image:                  &hcloud.Image{ID: 1},
		NodePool:               "my-pool",
		PlacementGroupStrategy: "spread",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should NOT have called create.
	if pgc.createCalls != 0 {
		t.Errorf("expected 0 PG create calls (reuse), got %d", pgc.createCalls)
	}
	// Should use the existing PG's ID.
	if sc.lastOpts.PlacementGroup == nil || sc.lastOpts.PlacementGroup.ID != existingID {
		t.Errorf("expected existing PG ID %d, got %v", existingID, sc.lastOpts.PlacementGroup)
	}
}

// TestCreate_SpreadStrategy_EmptyNodePool verifies the fallback PG name when
// NodePool is empty.
func TestCreate_SpreadStrategy_EmptyNodePool(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	_, _, err := p.Create(context.Background(), CreateOpts{
		Name:                   "n",
		ServerType:             "cx22",
		Location:               "nbg1",
		Image:                  &hcloud.Image{ID: 1},
		NodePool:               "", // empty
		PlacementGroupStrategy: "spread",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pgc.lastCreateOpts.Name != "karpenter-test-cluster" {
		t.Errorf("expected PG name %q for empty NodePool, got %q", "karpenter-test-cluster", pgc.lastCreateOpts.Name)
	}
}

// TestCreate_SpreadStrategy_ConcurrentCreatesShareOneGroup is the regression for
// the get-or-create race (#69) and the per-create list call (#70): a burst of
// concurrent creates for one pool must resolve the group exactly once.
func TestCreate_SpreadStrategy_ConcurrentCreatesShareOneGroup(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)

	var wg sync.WaitGroup
	for i := 0; i < spreadGroupMaxServers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := p.Create(context.Background(), CreateOpts{
				Name: fmt.Sprintf("n-%d", i), ServerType: "cx22", Location: "nbg1",
				Image: &hcloud.Image{ID: 1}, NodePool: "burst", PlacementGroupStrategy: "spread",
			}); err != nil {
				t.Errorf("create %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	if pgc.createCalls != 1 {
		t.Errorf("concurrent creates made %d placement groups, want 1", pgc.createCalls)
	}
	// One refresh of the pool: the legacy by-name lookup plus the labelled list.
	if pgc.listCalls != 2 {
		t.Errorf("concurrent creates listed placement groups %d times, want 2 (one refresh)", pgc.listCalls)
	}
	if len(pgc.groups) != 1 || sc.lastOpts.PlacementGroup.ID != pgc.groups[0].ID {
		t.Errorf("servers did not all land in the one group")
	}
}

// TestCreate_SpreadStrategy_ForgetsGroupOnNotFound checks a group deleted out of
// band is resolved afresh instead of failing every create on a stale cached ID.
func TestCreate_SpreadStrategy_ForgetsGroupOnNotFound(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "test-cluster", nil)
	opts := CreateOpts{Name: "n", ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}, NodePool: "pool"}

	if _, _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	// The group disappears out of band; the next create fails on the stale ID.
	pgc.groups = nil
	sc.createErr = hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "placement group not found"}
	if _, _, err := p.Create(context.Background(), opts); err == nil {
		t.Fatal("expected the create on a deleted group to fail")
	}
	sc.createErr = nil
	if _, _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if pgc.createCalls != 2 {
		t.Errorf("placement group created %d times, want 2 (once, then again after not_found)", pgc.createCalls)
	}
	if got := sc.lastOpts.PlacementGroup.ID; got != pgc.groups[0].ID {
		t.Errorf("create used group %d, want the recreated group %d", got, pgc.groups[0].ID)
	}
}

func spreadOpts(name, pool string) CreateOpts {
	return CreateOpts{Name: name, ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}, NodePool: pool, PlacementGroupStrategy: "spread"}
}

// groupSizes returns the member count of every group, keyed by name.
func groupSizes(pgc *mockPlacementGroupClient) map[string]int {
	out := map[string]int{}
	for _, g := range pgc.groups {
		out[g.Name] = len(g.Servers)
	}
	return out
}

// TestCreate_SpreadStrategy_RollsOverToIndexedGroups is the #69 ceiling: a pool
// larger than one spread group used to stop scaling at the group's cap.
func TestCreate_SpreadStrategy_RollsOverToIndexedGroups(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)

	for i := 0; i < 25; i++ {
		if _, _, err := p.Create(context.Background(), spreadOpts(fmt.Sprintf("n-%d", i), "pool")); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	want := map[string]int{"karpenter-c-pool": 10, "karpenter-c-pool-1": 10, "karpenter-c-pool-2": 5}
	if got := groupSizes(pgc); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("group sizes %v, want %v", got, want)
	}
	for _, g := range pgc.groups {
		if g.Labels[LabelPlacementGroupIndex] == "" || g.Labels[apiv1.ServerLabelNodePool] != "pool" ||
			g.Labels[apiv1.ServerLabelCluster] != "c" {
			t.Errorf("group %s is not labelled for its pool: %v", g.Name, g.Labels)
		}
	}
}

// A create that fails because hcloud removed the server gives its placement
// group slot back, as a create hcloud rejects outright does, so the cache does
// not take the group for full and the next create needs no re-read.
func TestCreate_FailedActionServerGoneReleasesPlacementGroupSlot(t *testing.T) {
	sc := newMockServerClient()
	sc.action = &hcloud.Action{ID: 1}
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	pgc.groups = []*hcloud.PlacementGroup{
		{ID: 1, Name: "karpenter-c-pool", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}},
	}
	waiter := &mockActionWaiter{err: hcloud.ActionError{Code: "resource_unavailable", Message: "create failed"}}
	waiter.then = func() {
		clear(sc.servers)
		pgc.groups[0].Servers = pgc.groups[0].Servers[:9]
	}
	p := NewProviderWithPlacementGroups(sc, pgc, "c", waiter)

	if _, _, err := p.Create(context.Background(), spreadOpts("n-0", "pool")); !karpcp.IsInsufficientCapacityError(err) {
		t.Fatalf("first Create error = %v, want insufficient capacity", err)
	}
	waiter.err, waiter.then = nil, nil
	lists := pgc.listCalls
	if _, _, err := p.Create(context.Background(), spreadOpts("n-1", "pool")); err != nil {
		t.Fatal(err)
	}
	if got := sc.lastOpts.PlacementGroup.ID; got != 1 || pgc.createCalls != 0 {
		t.Errorf("second server went into group %d with %d new groups, want group 1 and none", got, pgc.createCalls)
	}
	if pgc.listCalls != lists {
		t.Errorf("second create re-listed placement groups %d times, want 0: the failed create's slot was not released", pgc.listCalls-lists)
	}
}

// TestCreate_SpreadStrategy_PicksLeastFullGroup checks freed slots are reused,
// least-full first, instead of piling into one group or creating another.
func TestCreate_SpreadStrategy_PicksLeastFullGroup(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	pgc.groups = []*hcloud.PlacementGroup{
		{ID: 1, Name: "karpenter-c-pool", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
		{ID: 2, Name: "karpenter-c-pool-1", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{11, 12, 13, 14, 15, 16, 17},
			Labels: map[string]string{apiv1.ServerLabelManagedBy: "karpenter", apiv1.ServerLabelCluster: "c", apiv1.ServerLabelNodePool: "pool", LabelPlacementGroupIndex: "1"}},
		{ID: 3, Name: "karpenter-c-pool-2", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{18, 19},
			Labels: map[string]string{apiv1.ServerLabelManagedBy: "karpenter", apiv1.ServerLabelCluster: "c", apiv1.ServerLabelNodePool: "pool", LabelPlacementGroupIndex: "2"}},
	}
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)

	if _, _, err := p.Create(context.Background(), spreadOpts("n", "pool")); err != nil {
		t.Fatal(err)
	}
	if got := sc.lastOpts.PlacementGroup.ID; got != 3 {
		t.Errorf("server went into group %d, want the least-full group 3", got)
	}
	if pgc.createCalls != 0 {
		t.Errorf("created %d groups while existing ones had room", pgc.createCalls)
	}
}

// TestCreate_SpreadStrategy_IgnoresOtherPoolsGroups checks the node pool label
// keeps pool "a"'s overflow groups and pool "a-1"'s groups apart, although
// karpenter-c-a-1 would be a valid name for both.
func TestCreate_SpreadStrategy_IgnoresOtherPoolsGroups(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	pgc.groups = []*hcloud.PlacementGroup{
		{ID: 7, Name: "karpenter-c-a-1", Type: hcloud.PlacementGroupTypeSpread,
			Labels: map[string]string{apiv1.ServerLabelManagedBy: "karpenter", apiv1.ServerLabelCluster: "c", apiv1.ServerLabelNodePool: "a-1", LabelPlacementGroupIndex: "0"}},
	}
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)

	if _, _, err := p.Create(context.Background(), spreadOpts("n", "a")); err != nil {
		t.Fatal(err)
	}
	if got := sc.lastOpts.PlacementGroup.ID; got == 7 {
		t.Error("pool a placed a server in pool a-1's group")
	}
}

// TestCreate_SpreadStrategy_OverflowOnCreateError is the race the owner asked to
// see as a test: the chosen group fills between the count and the create (another
// controller, or a create the cache did not see), hcloud answers placement_error,
// and the provider must move to another group rather than fail or retry the same.
func TestCreate_SpreadStrategy_OverflowOnCreateError(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)

	if _, _, err := p.Create(context.Background(), spreadOpts("first", "pool")); err != nil {
		t.Fatal(err)
	}
	// The group fills behind the cache's back: it believes one member.
	for id := int64(1000); len(pgc.groups[0].Servers) < spreadGroupMaxServers; id++ {
		pgc.groups[0].Servers = append(pgc.groups[0].Servers, id)
	}

	server, _, err := p.Create(context.Background(), spreadOpts("second", "pool"))
	if err != nil {
		t.Fatalf("create after the group filled: %v", err)
	}
	if server == nil || sc.lastOpts.PlacementGroup.ID == pgc.groups[0].ID {
		t.Fatalf("server landed in the full group")
	}
	if len(pgc.groups) != 2 || len(pgc.groups[1].Servers) != 1 {
		t.Errorf("want the server in a new overflow group, groups: %v", groupSizes(pgc))
	}
	if sc.createCalls != 3 {
		t.Errorf("server create called %d times, want 3 (first, refused, retried)", sc.createCalls)
	}

	// The full group stays marked full: the next create goes straight to group 1.
	before := sc.createCalls
	if _, _, err := p.Create(context.Background(), spreadOpts("third", "pool")); err != nil {
		t.Fatal(err)
	}
	if sc.createCalls-before != 1 || sc.lastOpts.PlacementGroup.ID != pgc.groups[1].ID {
		t.Errorf("third create was not sent straight to the overflow group")
	}
}

// TestCreate_SpreadStrategy_OverflowRetriesOnlyOnce bounds the retry: a second
// placement_error is returned, not looped on.
func TestCreate_SpreadStrategy_OverflowRetriesOnlyOnce(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)
	sc.createErr = hcloud.Error{Code: hcloud.ErrorCodePlacementError, Message: "placement failed"}

	if _, _, err := p.Create(context.Background(), spreadOpts("n", "pool")); err == nil {
		t.Fatal("expected the second placement_error to be returned")
	}
	if sc.createCalls != 2 {
		t.Errorf("server create called %d times, want 2", sc.createCalls)
	}
}

// TestCreate_ExplicitPlacementGroupIDs checks operator-managed groups are used
// instead of provider-managed ones, least-full first, and never added to.
func TestCreate_ExplicitPlacementGroupIDs(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	sc.pgs = pgc
	pgc.groups = []*hcloud.PlacementGroup{
		{ID: 41, Name: "tf-a", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{1, 2, 3}},
		{ID: 42, Name: "tf-b", Type: hcloud.PlacementGroupTypeSpread, Servers: []int64{4}},
	}
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)
	opts := spreadOpts("n", "pool")
	opts.PlacementGroupIDs = []int64{41, 42}

	if _, _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if got := sc.lastOpts.PlacementGroup.ID; got != 42 {
		t.Errorf("server went into group %d, want the least-full explicit group 42", got)
	}

	// Fill both; the provider must refuse rather than create a group of its own.
	for _, g := range pgc.groups {
		for id := int64(100 * g.ID); len(g.Servers) < spreadGroupMaxServers; id++ {
			g.Servers = append(g.Servers, id)
		}
	}
	p.forgetPlacementGroups(pgPoolKey(opts, ""))
	_, _, err := p.Create(context.Background(), opts)
	if !errors.Is(err, ErrPlacementGroupsFull) {
		t.Errorf("full explicit groups: err = %v, want ErrPlacementGroupsFull", err)
	}
	if pgc.createCalls != 0 {
		t.Errorf("provider created %d groups although spec.placementGroupIDs is set", pgc.createCalls)
	}
}

// TestCreate_ExplicitPlacementGroupIDs_WithStrategyNone checks explicit groups
// apply even when the strategy is none (admission rejects the combination, but
// the provider must not silently drop the operator's groups if it gets through).
func TestCreate_ExplicitPlacementGroupIDs_WithStrategyNone(t *testing.T) {
	sc := newMockServerClient()
	pgc := newMockPlacementGroupClient()
	pgc.groups = []*hcloud.PlacementGroup{{ID: 41, Name: "tf-a", Type: hcloud.PlacementGroupTypeSpread}}
	p := NewProviderWithPlacementGroups(sc, pgc, "c", nil)
	opts := spreadOpts("n", "pool")
	opts.PlacementGroupStrategy = "none"
	opts.PlacementGroupIDs = []int64{41}

	if _, _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if sc.lastOpts.PlacementGroup == nil || sc.lastOpts.PlacementGroup.ID != 41 {
		t.Errorf("explicit group not applied: %v", sc.lastOpts.PlacementGroup)
	}
}

func nodeClaimOpts(name string) CreateOpts {
	return CreateOpts{Name: name, NodeClaim: name, ServerType: "cx22", Location: "nbg1", Image: &hcloud.Image{ID: 1}}
}

// TestCreate_RetryAfterLostResultAdoptsServer is the #61 leak: hcloud accepted
// the create, but the result never reached the NodeClaim (the process died, or
// the status patch failed). The retry must adopt that server, not create a
// second one and orphan the first.
func TestCreate_RetryAfterLostResultAdoptsServer(t *testing.T) {
	sc := newMockServerClient()
	sc.action = &hcloud.Action{ID: 1}
	p := NewProviderWithWaiter(sc, "test-cluster", &mockActionWaiter{})

	if _, _, err := p.Create(context.Background(), nodeClaimOpts("nc-1")); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	server, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-1"))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !adopted {
		t.Error("the retry did not report the server as adopted")
	}
	if sc.createCalls != 1 {
		t.Errorf("hcloud create called %d times, want 1: the retry created a duplicate", sc.createCalls)
	}
	if len(sc.servers) != 1 || server.ID != 100 {
		t.Errorf("retry returned server %d with %d servers in the project, want the original server 100 alone", server.ID, len(sc.servers))
	}
}

// racingServerClient hides existing servers from the first list call, the way a
// concurrent create for the same NodeClaim that lands just after the pre-create
// lookup does.
type racingServerClient struct {
	*mockServerClient
	lists int
}

func (r *racingServerClient) AllWithOpts(ctx context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	r.lists++
	if r.lists == 1 {
		return nil, nil
	}
	return r.mockServerClient.AllWithOpts(ctx, opts)
}

// TestCreate_AdoptsOnUniquenessError covers a duplicate-name create the
// pre-create lookup could not see: the create fails with uniqueness_error and
// the provider adopts the server that won, instead of failing the launch.
func TestCreate_AdoptsOnUniquenessError(t *testing.T) {
	sc := newMockServerClient()
	sc.uniqueNames = true
	existing := ownedServer(7, "nc-2")
	existing.Labels[apiv1.ServerLabelNodeClaim] = "nc-2"
	sc.servers[7] = existing
	p := NewProvider(&racingServerClient{mockServerClient: sc}, "test-cluster")

	got, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-2"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got.ID != 7 || !adopted || len(sc.servers) != 1 {
		t.Errorf("got server %d with %d servers, want server 7 adopted", got.ID, len(sc.servers))
	}
}

// TestCreate_PreCreateLookupAdopts checks the common retry path makes no create
// call at all when the NodeClaim's server already exists.
func TestCreate_PreCreateLookupAdopts(t *testing.T) {
	sc := newMockServerClient()
	existing := ownedServer(9, "nc-3")
	existing.Labels[apiv1.ServerLabelNodeClaim] = "nc-3"
	sc.servers[9] = existing
	p := NewProvider(sc, "test-cluster")

	got, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-3"))
	if err != nil || got.ID != 9 || !adopted || sc.createCalls != 0 {
		t.Fatalf("got %v, err %v, creates %d; want server 9 adopted without a create", got, err, sc.createCalls)
	}
}

// TestCreate_DoesNotAdoptOtherClustersOrDeletingServers checks adoption is scoped
// to this cluster's labelled servers and skips one already being deleted.
func TestCreate_DoesNotAdoptOtherClustersOrDeletingServers(t *testing.T) {
	sc := newMockServerClient()
	other := ownedServer(11, "nc-4")
	other.Labels[apiv1.ServerLabelCluster] = "other-cluster"
	other.Labels[apiv1.ServerLabelNodeClaim] = "nc-4"
	deleting := ownedServer(12, "nc-4")
	deleting.Labels[apiv1.ServerLabelNodeClaim] = "nc-4"
	deleting.Status = hcloud.ServerStatusDeleting
	sc.servers[11], sc.servers[12] = other, deleting
	p := NewProvider(sc, "test-cluster")

	got, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-4"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID == 11 || got.ID == 12 || adopted || sc.createCalls != 1 {
		t.Errorf("adopted server %d (creates %d); want a fresh server", got.ID, sc.createCalls)
	}
}

// TestCreate_LookupFailureFailsCreate makes sure an unreadable server list does
// not fall through to a blind create, which could duplicate a server.
func TestCreate_LookupFailureFailsCreate(t *testing.T) {
	sc := newMockServerClient()
	sc.listErr = errors.New("rate limited")
	p := NewProvider(sc, "test-cluster")
	if _, _, err := p.Create(context.Background(), nodeClaimOpts("nc-5")); err == nil {
		t.Fatal("expected the lookup failure to fail the create")
	}
	if sc.createCalls != 0 {
		t.Errorf("created a server without knowing whether one exists")
	}
}

// A new server records the NodeClass hash it is built from, with the hashing
// scheme, so a later attempt that adopts it can tell which spec it booted (#145).
func TestCreate_RecordsNodeClassHashOnServer(t *testing.T) {
	p := NewProvider(newMockServerClient(), "test-cluster")
	opts := nodeClaimOpts("nc-h")
	opts.NodeClassHash = "0123456789abcdef"
	server, adopted, err := p.Create(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if adopted {
		t.Error("a new server was reported as adopted")
	}
	if got := server.Labels[apiv1.ServerLabelNodeClassHash]; got != "0123456789abcdef" {
		t.Errorf("hash label = %q", got)
	}
	if got := server.Labels[apiv1.ServerLabelNodeClassHashVersion]; got != apiv1.NodeClassHashVersion {
		t.Errorf("hash version label = %q, want %q", got, apiv1.NodeClassHashVersion)
	}
}

// resentPostClient stands for a POST whose response timed out and that
// hcloud-go re-sent: hcloud created the server for the first copy, and the copy
// meets the stockout that server caused (hcloud checking stock before the name),
// or fails in another way set by err. hide keeps the server out of the first
// hideLists lists after the create, as a List that has not caught up.
type resentPostClient struct {
	*mockServerClient
	err       error
	hideLists int
	// onCreate runs after hcloud created the server, e.g. to cancel the caller.
	onCreate func()
	created  int64
}

func (r *resentPostClient) Create(ctx context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
	res, _, err := r.mockServerClient.Create(ctx, opts)
	if err != nil {
		return res, nil, err
	}
	r.created = res.Server.ID
	if r.onCreate != nil {
		r.onCreate()
	}
	return hcloud.ServerCreateResult{}, nil, r.err
}

func (r *resentPostClient) AllWithOpts(ctx context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := r.mockServerClient.AllWithOpts(ctx, opts)
	if r.created != 0 && r.hideLists > 0 {
		r.hideLists--
		return slices.DeleteFunc(out, func(s *hcloud.Server) bool { return s.ID == r.created }), err
	}
	return out, err
}

var errStockout = hcloud.Error{Code: hcloud.ErrorCodeResourceUnavailable, Message: "server type cx22 unavailable in nbg1"}

// A capacity error can answer a re-sent POST whose first copy created the
// server. Core deletes the NodeClaim on a capacity error, so Create looks the
// NodeClaim's server up first and adopts it (#146).
func TestCreate_CapacityErrorAdoptsTheNodeClaimsServer(t *testing.T) {
	sc := &resentPostClient{mockServerClient: newMockServerClient(), err: errStockout}
	p := NewProvider(sc, "test-cluster")
	got, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-c"))
	if err != nil {
		t.Fatalf("Create = %v, want the server created for the NodeClaim", err)
	}
	if !adopted || got.ID != sc.created || len(sc.servers) != 1 {
		t.Errorf("got server %d (adopted %v) with %d servers, want server %d adopted alone", got.ID, adopted, len(sc.servers), sc.created)
	}
}

// What the lookup after a capacity error may and may not conclude (#146).
func TestCreate_CapacityErrorLookup(t *testing.T) {
	t.Run("genuine stockout: one extra list, the offering is quarantined", func(t *testing.T) {
		sc := newMockServerClient()
		sc.createErr = errStockout
		p := NewProvider(sc, "test-cluster")
		_, _, err := p.Create(context.Background(), nodeClaimOpts("nc-g"))
		if !karpcp.IsInsufficientCapacityError(err) {
			t.Fatalf("err = %v, want insufficient capacity", err)
		}
		if st, loc, ok := QuarantineTarget(err); !ok || st != "cx22" || loc != "nbg1" {
			t.Errorf("QuarantineTarget = %s, %s, %v, want cx22, nbg1", st, loc, ok)
		}
		if sc.listCalls != 2 {
			t.Errorf("%d list calls, want 2: the pre-create lookup and one after the capacity error", sc.listCalls)
		}
	})
	t.Run("the lookup fails: retryable, not a capacity error", func(t *testing.T) {
		sc := &resentPostClient{mockServerClient: newMockServerClient(), err: errStockout}
		sc.onCreate = func() {
			sc.listErr = hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "rate limit exceeded"}
		}
		p := NewProvider(sc, "test-cluster")
		_, _, err := p.Create(context.Background(), nodeClaimOpts("nc-f"))
		if err == nil || karpcp.IsInsufficientCapacityError(err) {
			t.Fatalf("err = %v, want a plain error: core must not delete a NodeClaim whose server may exist", err)
		}
		if _, _, ok := QuarantineTarget(err); ok {
			t.Error("quarantined the offering on an answer that was not checked")
		}
		// The create error leads the chain, so the error metric keeps its code.
		if errorCode(err) != string(hcloud.ErrorCodeResourceUnavailable) || !strings.Contains(err.Error(), "rate_limit_exceeded") {
			t.Errorf("err = %v (code %s), want the create error's code and the lookup error", err, errorCode(err))
		}
	})
	t.Run("the caller is cancelled: retryable, not a capacity error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sc := &resentPostClient{mockServerClient: newMockServerClient(), err: errStockout, onCreate: cancel}
		p := NewProvider(sc, "test-cluster")
		_, _, err := p.Create(ctx, nodeClaimOpts("nc-x"))
		if err == nil || karpcp.IsInsufficientCapacityError(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want a plain error carrying context.Canceled", err)
		}
	})
	t.Run("the list lags: the capacity error stands, the orphan sweep is the backstop", func(t *testing.T) {
		sc := &resentPostClient{mockServerClient: newMockServerClient(), err: errStockout, hideLists: 1}
		p := NewProvider(sc, "test-cluster")
		_, _, err := p.Create(context.Background(), nodeClaimOpts("nc-l"))
		if !karpcp.IsInsufficientCapacityError(err) || len(sc.servers) != 1 {
			t.Fatalf("err = %v with %d servers, want insufficient capacity and the server left for the sweep", err, len(sc.servers))
		}
	})
	t.Run("only this cluster's server for this NodeClaim, not one being deleted", func(t *testing.T) {
		sc := newMockServerClient()
		other := ownedServer(11, "nc-s")
		other.Labels[apiv1.ServerLabelCluster] = "other-cluster"
		other.Labels[apiv1.ServerLabelNodeClaim] = "nc-s"
		deleting := ownedServer(12, "nc-s")
		deleting.Labels[apiv1.ServerLabelNodeClaim] = "nc-s"
		deleting.Status = hcloud.ServerStatusDeleting
		sibling := ownedServer(13, "nc-other")
		sibling.Labels[apiv1.ServerLabelNodeClaim] = "nc-other"
		sc.servers[11], sc.servers[12], sc.servers[13] = other, deleting, sibling
		sc.createErr = errStockout
		p := NewProvider(sc, "test-cluster")
		got, adopted, err := p.Create(context.Background(), nodeClaimOpts("nc-s"))
		if !karpcp.IsInsufficientCapacityError(err) || got != nil || adopted {
			t.Fatalf("got %v (adopted %v), err %v; want insufficient capacity, nothing adopted", got, adopted, err)
		}
	})
	t.Run("quota and terminal errors are not looked up", func(t *testing.T) {
		for _, code := range []hcloud.ErrorCode{hcloud.ErrorCodeResourceLimitExceeded, hcloud.ErrorCodeUnauthorized} {
			sc := newMockServerClient()
			sc.createErr = hcloud.Error{Code: code, Message: string(code)}
			p := NewProvider(sc, "test-cluster")
			_, _, err := p.Create(context.Background(), nodeClaimOpts("nc-q"))
			var ce *karpcp.CreateError
			if !errors.As(err, &ce) || sc.listCalls != 1 {
				t.Errorf("%s: err %v after %d list calls, want a CreateError after the pre-create lookup only "+
					"(core retries those, and the next attempt's lookup adopts)", code, err, sc.listCalls)
			}
		}
	})
}

func TestDelete_ProtectedServerExplainsTheFix(t *testing.T) {
	client := newMockServerClient()
	client.servers[7] = ownedServer(7, "node-7")
	client.deleteErr = hcloud.Error{Code: hcloud.ErrorCodeProtected, Message: "server is delete protected"}
	p := NewProvider(client, "test-cluster")

	err := p.Delete(context.Background(), FormatProviderID(7))
	if err == nil || karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("err = %v, want a plain error that keeps the NodeClaim terminating", err)
	}
	if !strings.Contains(err.Error(), "delete protection") || !strings.Contains(err.Error(), "disable-protection") {
		t.Errorf("error does not say how to clear the protection: %v", err)
	}
	if !hcloud.IsError(err, hcloud.ErrorCodeProtected) {
		t.Error("hcloud cause lost; the delete error metric could not label it")
	}
	if got := errorCode(err); got != "protected" {
		t.Errorf("errorCode = %q, want protected", got)
	}
}
