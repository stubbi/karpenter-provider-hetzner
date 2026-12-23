package instance

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/deadline"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/metrics"
)

// ServerClient is the narrow interface for the hcloud servers API needed by this provider.
type ServerClient interface {
	Create(ctx context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error)
	DeleteWithResult(ctx context.Context, server *hcloud.Server) (*hcloud.ServerDeleteResult, *hcloud.Response, error)
	GetByID(ctx context.Context, id int64) (*hcloud.Server, *hcloud.Response, error)
	AllWithOpts(ctx context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error)
}

// PlacementGroupClient is the narrow interface for the hcloud placement groups API.
type PlacementGroupClient interface {
	AllWithOpts(ctx context.Context, opts hcloud.PlacementGroupListOpts) ([]*hcloud.PlacementGroup, error)
	GetByID(ctx context.Context, id int64) (*hcloud.PlacementGroup, *hcloud.Response, error)
	Create(ctx context.Context, opts hcloud.PlacementGroupCreateOpts) (hcloud.PlacementGroupCreateResult, *hcloud.Response, error)
}

// ActionWaiter waits for hcloud actions to complete. *hcloud.ActionClient satisfies it.
type ActionWaiter interface {
	WaitFor(ctx context.Context, actions ...*hcloud.Action) error
}

// Provider wraps hcloud server CRUD operations for Karpenter.
type Provider struct {
	client      ServerClient
	pgClient    PlacementGroupClient
	waiter      ActionWaiter
	clusterName string

	// pgMu guards pgPools and serializes placement-group allocation. Without it a
	// scale-up burst ran one list+create pair per concurrent create on the same
	// name, all saw an empty list, and all created a group (#69); with it the
	// first create resolves the pool's groups and every other one reads the
	// cache, which also drops a list call from every create (#70).
	pgMu    sync.Mutex
	pgPools map[string]*pgPool
	nowFn   func() time.Time

	budgets deadline.Budgets

	// snapshot serves GetForDrift (snapshot.go); created on first use.
	snapshotOnce sync.Once
	snapshot     *serverSnapshot
}

// NewProvider returns a Provider that does NOT wait for hcloud actions to
// complete after server creation and has no placement-group support. Intended
// for tests; production uses NewProviderWithPlacementGroups.
func NewProvider(client ServerClient, clusterName string) *Provider {
	return &Provider{client: client, clusterName: clusterName, budgets: deadline.Defaults()}
}

// NewProviderWithWaiter returns a Provider that blocks after server creation
// until all hcloud create actions complete, but has no placement-group support.
// Intended for tests; production uses NewProviderWithPlacementGroups.
func NewProviderWithWaiter(client ServerClient, clusterName string, waiter ActionWaiter) *Provider {
	return &Provider{client: client, waiter: waiter, clusterName: clusterName, budgets: deadline.Defaults()}
}

// NewProviderWithPlacementGroups returns a Provider that supports placement
// groups and waits for hcloud create actions to complete. This is the
// production constructor.
func NewProviderWithPlacementGroups(client ServerClient, pgClient PlacementGroupClient, clusterName string, waiter ActionWaiter) *Provider {
	return &Provider{client: client, pgClient: pgClient, waiter: waiter, clusterName: clusterName, budgets: deadline.Defaults()}
}

// WithBudgets replaces the per-class context budgets (see package deadline).
// Production keeps the defaults; tests shrink them.
func (p *Provider) WithBudgets(b deadline.Budgets) *Provider {
	p.budgets = b
	return p
}

// CreateOpts contains all parameters needed to create a Hetzner server node.
type CreateOpts struct {
	Name                   string
	ServerType             string
	Location               string
	Image                  *hcloud.Image
	NetworkID              int64
	FirewallIDs            []int64
	SSHKeyIDs              []int64
	Labels                 map[string]string
	UserData               string
	NodeClaim              string
	NodePool               string
	PlacementGroupStrategy string
	// PlacementGroupIDs, when set, are the operator-managed spread groups to place
	// servers in instead of the provider-managed ones.
	PlacementGroupIDs []int64
	EnablePublicIPv4  bool
	EnablePublicIPv6  bool
	// NodeClassHash is the hash of the NodeClass spec the server is built from.
	// It is recorded on the server with the current hashing scheme, so an attempt
	// that adopts the server later can read it back (#145).
	NodeClassHash string
}

// placementGroupName returns the deterministic placement group name for a node
// pool, scoped to the cluster so two clusters sharing a Hetzner project (and a
// node-pool name) do not collide on the same placement group. When nodePool is
// empty it falls back to the cluster-scoped default.
func placementGroupName(clusterName, nodePool string) string {
	base := "karpenter-" + clusterName
	if nodePool == "" {
		return base
	}
	return base + "-" + nodePool
}

// Create provisions a new Hetzner server, merging Karpenter management labels.
// adopted reports that the server is one an earlier attempt created for the
// NodeClaim, found instead of creating another: it was built from that attempt's
// offering and NodeClass, which need not be this call's (#145).
func (p *Provider) Create(ctx context.Context, opts CreateOpts) (server *hcloud.Server, adopted bool, err error) {
	start := time.Now()
	server, adopted, err = p.create(ctx, opts)
	result := metrics.ResultSuccess
	if err != nil {
		result = metrics.ResultError
		metrics.RecordServerCreateError(errorCode(err))
	}
	metrics.RecordServerCreate(result, time.Since(start))
	return server, adopted, err
}

// errorCode returns the hcloud error code in err's chain, or "other": a bounded
// label value that tells quota (resource_limit_exceeded) from a type being out of
// stock (resource_unavailable).
func errorCode(err error) string {
	var he hcloud.Error
	if errors.As(err, &he) && he.Code != "" {
		return string(he.Code)
	}
	return "other"
}

// waitFailureReason labels why a create action wait ended early: "failed" only
// when an action itself reported an error, "error" when polling the actions
// failed (rate limit, 5xx), which says nothing about the server.
func waitFailureReason(err error) string {
	var actionErr hcloud.ActionError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &actionErr):
		return "failed"
	default:
		return "error"
	}
}

// FindForNodeClaim returns the server this cluster already created for a
// NodeClaim, or nil. Every server carries the karpenter.sh/nodeclaim label, so a
// create that is retried after hcloud accepted it -- the status patch failed, the
// context was cancelled by a rolling update or a leader handover, the process
// died -- finds the first attempt's server here instead of creating a second one
// and orphaning the first (#61). The lookup is scoped to this cluster's servers
// labelled for the NodeClaim, and an error means the answer is unknown, never
// that there is no server.
func (p *Provider) FindForNodeClaim(ctx context.Context, nodeClaim string) (*hcloud.Server, error) {
	servers, err := p.client.AllWithOpts(ctx, hcloud.ServerListOpts{
		ListOpts: hcloud.ListOpts{
			LabelSelector: fmt.Sprintf("%s=%s,%s=%s,%s=%s",
				apiv1.ServerLabelManagedBy, apiv1.ServerValueManagedBy,
				apiv1.ServerLabelCluster, p.clusterName,
				apiv1.ServerLabelNodeClaim, nodeClaim),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("looking up existing server for nodeclaim %q: %w", nodeClaim, err)
	}
	for _, s := range servers {
		// A server already being deleted cannot be adopted; creating a fresh one
		// is right, and its name is free again once the delete completes.
		if s.Status == hcloud.ServerStatusDeleting {
			continue
		}
		return s, nil
	}
	return nil, nil
}

// create is the internal implementation of Create, instrumented by Create().
func (p *Provider) create(ctx context.Context, opts CreateOpts) (*hcloud.Server, bool, error) {
	log := logf.FromContext(ctx)
	// Everything up to hcloud accepting the request (the adoption lookup,
	// placement-group resolution and servers.Create) runs under the submission
	// budget. The boot wait below gets its own budget derived from ctx, not from
	// submitCtx: once the server exists, the submission deadline must not be able
	// to cancel the wait and orphan it (#61), while a cancellation of ctx itself
	// still ends the wait.
	submitCtx, cancelSubmit := context.WithTimeout(ctx, p.budgets.CreateSubmit)
	defer cancelSubmit()
	if opts.NodeClaim != "" {
		existing, err := p.FindForNodeClaim(submitCtx, opts.NodeClaim)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			log.Info("adopting server already created for this nodeclaim",
				"name", opts.Name, "serverID", existing.ID, "nodeClaim", opts.NodeClaim)
			return existing, true, nil
		}
	}
	labels := make(map[string]string, len(opts.Labels)+len(apiv1.ProviderServerLabels))
	for k, v := range opts.Labels {
		// The provider's own keys come from the provider alone, also when this
		// create has no NodePool to set (#147). Admission refuses them in
		// spec.labels; a NodeClass admitted before that rule may still carry one.
		if apiv1.IsProviderServerLabel(k) {
			continue
		}
		labels[k] = v
	}
	labels[apiv1.ServerLabelManagedBy] = apiv1.ServerValueManagedBy
	labels[apiv1.ServerLabelCluster] = p.clusterName
	if opts.NodeClaim != "" {
		labels[apiv1.ServerLabelNodeClaim] = opts.NodeClaim
	}
	if opts.NodePool != "" {
		labels[apiv1.ServerLabelNodePool] = opts.NodePool
	}
	if opts.NodeClassHash != "" {
		labels[apiv1.ServerLabelNodeClassHash] = opts.NodeClassHash
		labels[apiv1.ServerLabelNodeClassHashVersion] = apiv1.NodeClassHashVersion
	}

	// Build networks list.
	var networks []*hcloud.Network
	if opts.NetworkID > 0 {
		networks = []*hcloud.Network{{ID: opts.NetworkID}}
	}

	// Build firewalls list.
	var firewalls []*hcloud.ServerCreateFirewall
	for _, fwID := range opts.FirewallIDs {
		firewalls = append(firewalls, &hcloud.ServerCreateFirewall{
			Firewall: hcloud.Firewall{ID: fwID},
		})
	}

	// Build SSH keys list.
	var sshKeys []*hcloud.SSHKey
	for _, keyID := range opts.SSHKeyIDs {
		sshKeys = append(sshKeys, &hcloud.SSHKey{ID: keyID})
	}

	createOpts := hcloud.ServerCreateOpts{
		Name:       opts.Name,
		ServerType: &hcloud.ServerType{Name: opts.ServerType},
		Image:      opts.Image,
		Location:   &hcloud.Location{Name: opts.Location},
		Networks:   networks,
		Firewalls:  firewalls,
		SSHKeys:    sshKeys,
		Labels:     labels,
		UserData:   opts.UserData,
	}

	createOpts.PublicNet = &hcloud.ServerCreatePublicNet{
		EnableIPv4: opts.EnablePublicIPv4,
		EnableIPv6: opts.EnablePublicIPv6,
	}

	// Apply a placement group when strategy is "spread" (or empty, since spread
	// is the kubebuilder default), or when the NodeClass names its own groups.
	// Strategy "none" without explicit groups intentionally skips this.
	usePG := p.pgClient != nil && (len(opts.PlacementGroupIDs) > 0 || opts.PlacementGroupStrategy != "none")
	excluded := map[int64]bool{}
	var result hcloud.ServerCreateResult
	var pgID int64
	var pgKey string
	for attempt := 0; ; attempt++ {
		if usePG {
			var err error
			pgID, pgKey, err = p.acquirePlacementGroup(submitCtx, opts, excluded)
			if err != nil {
				return nil, false, fmt.Errorf("resolving placement group: %w", err)
			}
			createOpts.PlacementGroup = &hcloud.PlacementGroup{ID: pgID}
		}

		var err error
		result, _, err = p.client.Create(submitCtx, createOpts)
		if err == nil {
			break
		}
		if usePG {
			switch {
			case hcloud.IsError(err, hcloud.ErrorCodePlacementError):
				// The group is full (or cannot take this server). Counts are
				// checked before every create, but concurrent creates race past
				// that check, so overflow has to be handled here too: mark the
				// group full and try once more with another one.
				p.markPlacementGroupFull(pgKey, pgID)
				if attempt == 0 {
					excluded[pgID] = true
					log.Info("placement group refused the server; retrying with another group",
						"name", opts.Name, "placementGroupID", pgID)
					continue
				}
			case hcloud.IsError(err, hcloud.ErrorCodeNotFound):
				// Most likely a cached group was deleted out of band; re-read the
				// pool on the next attempt.
				p.forgetPlacementGroups(pgKey)
			default:
				p.releasePlacementGroup(pgKey, pgID)
			}
		}
		return p.adoptAfterCreateError(submitCtx, opts, err)
	}
	cancelSubmit()

	server, err := p.awaitCreate(ctx, opts, result)
	if err != nil {
		if usePG {
			p.releasePlacementGroup(pgKey, pgID)
		}
		return nil, false, err
	}
	pgAttached := createOpts.PlacementGroup != nil
	imageID := int64(0)
	if opts.Image != nil {
		imageID = opts.Image.ID
	}
	log.Info("created server",
		"name", opts.Name,
		"serverType", opts.ServerType,
		"location", opts.Location,
		"imageID", imageID,
		"placementGroupAttached", pgAttached,
	)
	return server, false, nil
}

// adoptAfterCreateError looks for the NodeClaim's server after a create that
// failed in a way an earlier attempt's server can explain, and adopts it.
//
//   - uniqueness_error: an earlier attempt for this NodeClaim got as far as
//     hcloud, e.g. its create raced this one.
//   - a capacity error: hcloud-go re-sends a POST whose response timed out, and
//     the copy can meet the stockout or full location that the first copy's
//     server caused, if hcloud checks stock before the name. Core deletes the
//     NodeClaim on a capacity error, which would leave that server to the orphan
//     sweep (#146).
//
// The lookup runs under the submission budget (ctx) and is scoped to this
// cluster's servers labelled for the NodeClaim. When it finds nothing (a
// genuine stockout, or a server List does not show yet), the create error
// stands, and the orphan sweep is the backstop for a lagging List. When it
// fails, a capacity error is returned as a plain, retryable error instead:
// failing the launch would make core delete a NodeClaim whose server may exist,
// and the next attempt looks again before creating. Other errors are retried by
// core on the same NodeClaim, and the next attempt's pre-create lookup adopts.
func (p *Provider) adoptAfterCreateError(ctx context.Context, opts CreateOpts, createErr error) (*hcloud.Server, bool, error) {
	mapped := MapCreateError(createErr, opts.ServerType, opts.Location)
	duplicate := hcloud.IsError(createErr, hcloud.ErrorCodeUniquenessError)
	capacity := ClassifyCreateError(createErr).Class == ClassCapacity
	if opts.NodeClaim == "" || (!duplicate && !capacity) {
		return nil, false, mapped
	}
	existing, err := p.FindForNodeClaim(ctx, opts.NodeClaim)
	switch {
	case err == nil && existing != nil:
		logf.FromContext(ctx).Info("adopting server after a failed create",
			"name", opts.Name, "serverID", existing.ID, "nodeClaim", opts.NodeClaim, "code", errorCode(createErr))
		return existing, true, nil
	case err != nil && capacity:
		return nil, false, fmt.Errorf("creating server: %w; retried rather than failed as a capacity error, because %w", createErr, err)
	default:
		return nil, false, mapped
	}
}

// awaitCreate waits for the create action and any follow-up actions, so Create
// only reports a server that is actually being provisioned. A failed wait still
// returns the server hcloud accepted: an error would leave it with no provider
// ID on the NodeClaim, and core deletes a NodeClaim that has not launched within
// LaunchTimeout without ever calling Delete (#133). Once recorded, a server that
// never boots is removed through the registration timeout and the NodeClaim
// finalizer, and a retry would adopt this same server anyway. The exception is
// a failed action after which hcloud has removed the server, as a placement
// failure under a stockout does: there is nothing to record, so it is reported
// as the offering being unavailable and core retries elsewhere at once.
func (p *Provider) awaitCreate(ctx context.Context, opts CreateOpts, result hcloud.ServerCreateResult) (*hcloud.Server, error) {
	if p.waiter == nil {
		return result.Server, nil
	}
	actions := make([]*hcloud.Action, 0, 1+len(result.NextActions))
	if result.Action != nil {
		actions = append(actions, result.Action)
	}
	actions = append(actions, result.NextActions...)
	if len(actions) == 0 {
		return result.Server, nil
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, p.budgets.BootWait)
	defer cancelWait()
	err := p.waiter.WaitFor(waitCtx, actions...)
	if err == nil {
		return result.Server, nil
	}
	metrics.RecordServerCreateWaitFailure(waitFailureReason(err))
	log := logf.FromContext(ctx).WithValues("name", opts.Name, "serverID", result.Server.ID)
	var actionErr hcloud.ActionError
	if errors.As(err, &actionErr) {
		if server, getErr := p.Get(ctx, FormatProviderID(result.Server.ID)); getErr == nil && server == nil {
			log.Error(err, "create action failed and hcloud removed the server")
			return nil, offeringUnavailable(fmt.Errorf("create action failed and hcloud removed the server: %w", err), opts.ServerType, opts.Location)
		}
	}
	log.Error(err, "create actions did not complete; returning the accepted server")
	return result.Server, nil
}

// Delete removes the server identified by providerID. It returns nil once the
// deletion has been triggered (Hetzner deletes asynchronously), and a
// cloudprovider.NodeClaimNotFoundError once the server no longer exists — the
// signal Karpenter's termination controller uses to finalize the NodeClaim.
func (p *Provider) Delete(ctx context.Context, providerID string) error {
	err := p.delete(ctx, providerID)
	// A NodeClaimNotFoundError means the instance is already terminated, which is
	// the expected steady-state result of a completed deletion — not a failure —
	// so it must not be counted as a server-delete error.
	result := metrics.ResultSuccess
	if err != nil && !karpcp.IsNodeClaimNotFoundError(err) {
		result = metrics.ResultError
		metrics.RecordServerDeleteError(errorCode(err))
	}
	metrics.RecordServerDelete(result)
	return err
}

// delete is the internal implementation of Delete, instrumented by Delete().
func (p *Provider) delete(ctx context.Context, providerID string) error {
	ctx, cancel := context.WithTimeout(ctx, p.budgets.Delete)
	defer cancel()
	log := logf.FromContext(ctx)
	id, err := ParseProviderID(providerID)
	if err != nil {
		return fmt.Errorf("parsing provider ID %q: %w", providerID, err)
	}

	server, _, err := p.client.GetByID(ctx, id)
	if err != nil {
		if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
			return karpcp.NewNodeClaimNotFoundError(fmt.Errorf("server %d not found", id))
		}
		return fmt.Errorf("getting server %d: %w", id, err)
	}
	if server == nil {
		// Server already gone. Per the CloudProvider.Delete contract, return a
		// NodeClaimNotFoundError (not nil) once the instance is terminated — it is
		// the signal Karpenter's termination controller uses to remove the NodeClaim
		// finalizer. Returning nil makes it requeue indefinitely and leaks the NodeClaim.
		return karpcp.NewNodeClaimNotFoundError(fmt.Errorf("server %d not found", id))
	}
	// The API token can delete every server in the project, which may hold other
	// clusters and non-Karpenter servers. Only delete what List would return. A plain
	// error keeps the NodeClaim terminating and loud instead of forgetting it.
	if server.Labels[apiv1.ServerLabelManagedBy] != apiv1.ServerValueManagedBy ||
		server.Labels[apiv1.ServerLabelCluster] != p.clusterName {
		return fmt.Errorf("refusing to delete server %d (%s): not labelled %s=%s,%s=%s",
			id, server.Name, apiv1.ServerLabelManagedBy, apiv1.ServerValueManagedBy,
			apiv1.ServerLabelCluster, p.clusterName)
	}

	log.Info("deleting server", "serverID", id)
	_, _, err = p.client.DeleteWithResult(ctx, server)
	if err != nil {
		if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
			return karpcp.NewNodeClaimNotFoundError(fmt.Errorf("server %d not found", id))
		}
		if hcloud.IsError(err, hcloud.ErrorCodeProtected) {
			// Delete protection was enabled out of band. Retrying cannot clear it,
			// so say exactly what to do: the NodeClaim stays terminating (and its
			// finalizer in place) until someone removes the protection.
			return fmt.Errorf("deleting server %d (%s): delete protection is enabled on the server; "+
				"disable it in the Hetzner console or with `hcloud server disable-protection %d delete` "+
				"so the NodeClaim can finalize: %w", id, server.Name, id, err)
		}
		return fmt.Errorf("deleting server %d: %w", id, err)
	}
	return nil
}

// Get retrieves the server identified by providerID. Returns nil if not found.
func (p *Provider) Get(ctx context.Context, providerID string) (*hcloud.Server, error) {
	ctx, cancel := context.WithTimeout(ctx, p.budgets.Read)
	defer cancel()
	id, err := ParseProviderID(providerID)
	if err != nil {
		return nil, fmt.Errorf("parsing provider ID %q: %w", providerID, err)
	}

	server, _, err := p.client.GetByID(ctx, id)
	if err != nil {
		if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting server %d: %w", id, err)
	}
	return server, nil
}

// GetForDrift is Get for drift checks: it reads the server from a shared snapshot of
// this cluster's servers, refreshed at most every DefaultSnapshotTTL, instead of making
// one request per call (snapshot.go). Create, Delete and liveness keep using Get.
func (p *Provider) GetForDrift(ctx context.Context, providerID string) (*hcloud.Server, error) {
	id, err := ParseProviderID(providerID)
	if err != nil {
		return nil, fmt.Errorf("parsing provider ID %q: %w", providerID, err)
	}
	p.snapshotOnce.Do(func() {
		p.snapshot = newServerSnapshot(p.List, func(ctx context.Context, id int64) (*hcloud.Server, error) {
			return p.Get(ctx, FormatProviderID(id))
		}, DefaultSnapshotTTL, p.now)
	})
	return p.snapshot.Get(ctx, id)
}

// List returns all servers managed by this Karpenter instance.
func (p *Provider) List(ctx context.Context) ([]*hcloud.Server, error) {
	ctx, cancel := context.WithTimeout(ctx, p.budgets.Read)
	defer cancel()
	opts := hcloud.ServerListOpts{
		ListOpts: hcloud.ListOpts{
			LabelSelector: fmt.Sprintf("%s=%s,%s=%s",
				apiv1.ServerLabelManagedBy, apiv1.ServerValueManagedBy,
				apiv1.ServerLabelCluster, p.clusterName),
		},
	}
	servers, err := p.client.AllWithOpts(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("listing karpenter servers: %w", err)
	}
	return servers, nil
}

// ParseProviderID parses a Hetzner provider ID of the form "hcloud://<id>" and returns the integer ID.
func ParseProviderID(providerID string) (int64, error) {
	if !strings.HasPrefix(providerID, apiv1.ProviderIDPrefix) {
		return 0, fmt.Errorf("provider ID %q must start with %q", providerID, apiv1.ProviderIDPrefix)
	}
	idStr := strings.TrimPrefix(providerID, apiv1.ProviderIDPrefix)
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid server ID in provider ID %q: %w", providerID, err)
	}
	return id, nil
}

// FormatProviderID formats a Hetzner server ID as a Karpenter provider ID.
func FormatProviderID(serverID int64) string {
	return apiv1.ProviderIDPrefix + strconv.FormatInt(serverID, 10)
}
