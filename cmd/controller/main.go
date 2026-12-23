package main

import (
	"github.com/awslabs/operatorpkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"

	// Register karpenter core types into the default k8s scheme.
	_ "sigs.k8s.io/karpenter/pkg/apis/v1"

	"sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	"sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/operator"

	// Register our HCloudNodeClass v1 types.
	_ "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"

	hetznercp "github.com/paperclipinc/karpenter-provider-hetzner/pkg/cloudprovider"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/controllers/nodeclass"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/controllers/orphan"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/controllers/pricehealth"
	hetznerop "github.com/paperclipinc/karpenter-provider-hetzner/pkg/operator"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/imagefamily"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instancetype"
)

func main() {
	ctx, op := operator.NewOperator()

	cfg, err := hetznerop.LoadConfig()
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to load config")
		return
	}

	// Create the Hetzner Cloud API client. Built from cfg so the API timeout is
	// applied to the HTTP client the SDK is constructed with; it cannot be set
	// afterwards.
	hcloudClient, err := hetznerop.NewHCloudClient(cfg)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to create Hetzner Cloud client")
		return
	}

	// Fail fast on a token Hetzner rejects, instead of starting healthy and failing
	// every create. Transient failures only warn: see ValidateToken.
	tokenWarning, err := hetznerop.ValidateToken(ctx, &hcloudClient.Server)
	if err != nil {
		log.FromContext(ctx).Error(err, "Hetzner API token check failed")
		return
	}
	if tokenWarning != nil {
		log.FromContext(ctx).Error(tokenWarning, "Hetzner API token check inconclusive")
	}

	// Create the three providers.
	instanceProvider := instance.NewProviderWithPlacementGroups(&hcloudClient.Server, &hcloudClient.PlacementGroup, cfg.ClusterName, &hcloudClient.Action)
	typeProvider := instancetype.NewProvider(&hcloudClient.ServerType)
	imageProvider := imagefamily.NewProvider(&hcloudClient.Image)

	// Create the cloud provider.
	baseCloudProvider := hetznercp.NewCloudProvider(
		op.GetClient(),
		instanceProvider,
		typeProvider,
		imageProvider,
	)

	// Wrap with the overlay decorator (required by NewControllers).
	cloudProvider := overlay.Decorate(baseCloudProvider, op.GetClient(), op.InstanceTypeStore)

	// With the NodeRepair gate on, core rejects an invalid repair policy set;
	// exit rather than start without repair.
	repairPolicyMatcher, err := health.NewRepairPolicyMatcher(ctx, cloudProvider)
	if err != nil {
		log.FromContext(ctx).Error(err, "invalid repair policies")
		return
	}

	// Create cluster state.
	clusterState := state.NewCluster(op.Clock, op.GetClient(), cloudProvider, state.WithRepairPolicyMatcher(repairPolicyMatcher))

	// Our NodeClass status controller (network + image validation, Ready).
	nodeClassController := nodeclass.NewController(op.GetClient(), &hcloudClient.Network, &hcloudClient.Location, &hcloudClient.Firewall, &hcloudClient.SSHKey, imageProvider)

	providerControllers := []controller.Controller{
		nodeClassController,
		// Keeps the NodeClass hash current and stamps NodeClaims launched before it
		// existed, so NodeClass drift never rolls a fleet on upgrade.
		nodeclass.NewHashController(op.GetClient()),
		// Reports nodes core prices at zero and so never consolidates (#54). Takes
		// the decorated provider: that is the catalogue core prices against.
		pricehealth.NewController(op.GetClient(), cloudProvider, op.Clock.Now),
	}
	if cfg.OrphanGCEnabled {
		// Reclaims servers created for a NodeClaim that no longer exists and that
		// Karpenter never registered as a Node (#61, #128). Core has no owner for
		// that direction.
		providerControllers = append(providerControllers,
			orphan.NewController(op.GetClient(), op.GetAPIReader(), instanceProvider, cfg.OrphanGCGracePeriod, op.Clock.Now))
	}

	// Wire and start all controllers.
	op.WithControllers(ctx, append(
		controllers.NewControllers(
			ctx,
			op.Manager,
			op.Clock,
			op.GetClient(),
			op.EventRecorder,
			cloudProvider,
			baseCloudProvider,
			clusterState,
			op.InstanceTypeStore,
			op.PredictionStore,
		),
		providerControllers...,
	)...).Start(ctx)
}
