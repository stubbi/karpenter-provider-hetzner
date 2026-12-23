package v1

const (
	Group   = "karpenter.hetzner.cloud"
	Version = "v1"

	LabelCPUType      = Group + "/cpu-type"
	LabelServerFamily = Group + "/server-family"
	LabelLocation     = Group + "/location"

	// LabelCSILocation is the topology domain the hcloud CSI driver uses for
	// PersistentVolume nodeAffinity and CSINode topology (see
	// hetznercloud/csi-driver#333). It is aliased to topology.kubernetes.io/zone
	// in normalizedlabels.go so Karpenter can volume-schedule PVC pods.
	LabelCSILocation = "csi.hetzner.cloud/location"

	ProviderIDPrefix = "hcloud://"

	ServerLabelManagedBy = "karpenter.sh/managed-by"
	ServerLabelCluster   = "karpenter.sh/cluster"
	ServerLabelNodeClaim = "karpenter.sh/nodeclaim"
	ServerLabelNodePool  = "karpenter.sh/nodepool"
	ServerValueManagedBy = "karpenter"
)

// ProviderServerLabels are the server labels the provider sets itself and finds
// its servers by. spec.labels may not set them: create overwrites them, so a
// NodeClass that named one with another value would see every server it
// launches as LabelsDrift (#147). The CRD refuses them at admission with a CEL
// rule that lists the same keys (on HCloudNodeClassSpec.Labels; a test keeps
// the two in step), and label drift skips them for NodeClasses admitted before
// that rule existed.
var ProviderServerLabels = []string{
	ServerLabelManagedBy,
	ServerLabelCluster,
	ServerLabelNodeClaim,
	ServerLabelNodePool,
}

// IsProviderServerLabel reports whether key is one of ProviderServerLabels.
func IsProviderServerLabel(key string) bool {
	for _, k := range ProviderServerLabels {
		if k == key {
			return true
		}
	}
	return false
}
