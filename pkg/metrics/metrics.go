// Package metrics defines and registers Prometheus metrics for the Hetzner
// Karpenter provider under the "karpenter_hetzner_" namespace.
//
// All metrics are registered once in an init() against controller-runtime's
// shared Registry so they coexist safely with karpenter-core metrics.
// Callers import this package for its side-effects and then invoke the helper
// functions (RecordServerCreate, RecordServerDelete, RecordDrift,
// RecordCacheHit, RecordCacheMiss) to instrument hot paths.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Metric label values for the "result" label.
const (
	ResultSuccess = "success"
	ResultError   = "error"
)

var (
	// serverCreateTotal counts server create attempts by result (success|error).
	serverCreateTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_create_total",
		Help:      "Total number of Hetzner server create calls by result.",
	}, []string{"result"})

	// serverCreateErrorsTotal counts failed server creates by hcloud error code, so
	// quota exhaustion (resource_limit_exceeded) is visible on its own rather than
	// hidden among capacity errors Karpenter routes around.
	serverCreateErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_create_errors_total",
		Help:      "Total number of failed Hetzner server creates by hcloud error code.",
	}, []string{"code"})

	// serverCreateDurationSeconds measures how long server creates take (wall
	// time from Create call through action-wait completion).
	serverCreateDurationSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_create_duration_seconds",
		Help:      "Duration of Hetzner server create operations in seconds.",
		Buckets:   []float64{1, 5, 10, 20, 30, 60, 120},
	})

	// serverDeleteTotal counts server delete attempts by result (success|error).
	serverDeleteTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_delete_total",
		Help:      "Total number of Hetzner server delete calls by result.",
	}, []string{"result"})

	// serverDeleteErrorsTotal counts failed server deletes by hcloud error code,
	// so a protected server or a bad token is distinguishable from a transient
	// API failure. A separate series keeps server_delete_total's labels stable.
	serverDeleteErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_delete_errors_total",
		Help:      "Total number of failed Hetzner server deletes by hcloud error code.",
	}, []string{"code"})

	// hcloudAPICallsTotal counts hcloud API calls by operation and result. We
	// scope it to the operations we actually instrument (server_create,
	// server_delete, placement_group, image_list) to keep label cardinality
	// predictable without threading a counter through every internal helper.
	hcloudAPICallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "hcloud_api_calls_total",
		Help:      "Total number of hcloud API calls by operation and result.",
	}, []string{"operation", "result"})

	// driftDetectedTotal counts drift detections by reason.
	driftDetectedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "drift_detected_total",
		Help:      "Total number of drift detections by reason.",
	}, []string{"reason"})

	// selectionSkippedTotal counts launches whose instance-type selection had to pass
	// over an architecture, by architecture and reason. Incremented once per architecture
	// per launch rather than once per skipped type, so the rate tracks how often the
	// provider routes around the problem instead of how many types hcloud happens to
	// publish. The common case is non-terminal -- a cheaper candidate is skipped and a
	// pricier one launches -- so nothing else in the system reveals it.
	selectionSkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "instance_type_selection_skipped_total",
		Help:      "Total number of launches that skipped an architecture during instance-type selection, by architecture and reason.",
	}, []string{"arch", "reason"})

	// imageResolutionErrorsTotal counts image lookups that failed without proving the
	// image absent. The NodeClass stays Ready in that case, so nothing else surfaces it.
	imageResolutionErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "image_resolution_errors_total",
		Help:      "Total number of image lookups that failed without proving the image absent.",
	})

	// rateLimit* mirror the hcloud RateLimit-* response headers. The hourly budget is
	// per project and shared with every other client on the token (the cloud
	// controller manager, the CSI driver), so when it runs out those fail too; these
	// gauges are what points at the cause.
	rateLimitLimit = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "karpenter_hetzner",
		Name:      "hcloud_ratelimit_limit",
		Help:      "hcloud API request budget per hour, from the last RateLimit-Limit header seen.",
	})
	rateLimitRemaining = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "karpenter_hetzner",
		Name:      "hcloud_ratelimit_remaining",
		Help:      "hcloud API requests remaining in the current budget, from the last RateLimit-Remaining header seen.",
	})
	rateLimitReset = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "karpenter_hetzner",
		Name:      "hcloud_ratelimit_reset_timestamp_seconds",
		Help:      "Unix time at which the hcloud API request budget is fully replenished, from the last RateLimit-Reset header seen.",
	})

	// orphanedServersReclaimedTotal counts servers deleted by the orphan
	// controller: created for a NodeClaim that no longer exists, never a Node.
	orphanedServersReclaimedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "orphaned_servers_reclaimed_total",
		Help:      "Total number of orphaned Hetzner servers (NodeClaim gone, never registered) deleted.",
	})

	// serverCreateWaitFailuresTotal counts creates whose action wait ended without
	// the actions completing. The create still returns the accepted server
	// (#133), so these are not in serverCreateErrorsTotal.
	serverCreateWaitFailuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "server_create_wait_failures_total",
		Help:      "Total number of Hetzner server creates whose create actions did not complete, by reason (timeout, canceled, failed, error).",
	}, []string{"reason"})

	// nodesPriceUnresolved counts registered Karpenter nodes that core prices at
	// zero, by reason. Consolidation never replaces such a node.
	nodesPriceUnresolved = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "karpenter_hetzner",
		Name:      "nodes_price_unresolved",
		Help:      "Registered Karpenter nodes whose price does not resolve to an offering, by reason. Karpenter does not consolidate them.",
	}, []string{"reason"})

	// priceHealthLastSuccess is when the price health scan last completed, 0 before
	// the first. The gauge above keeps its values when a scan fails, so this is
	// what says whether they are current.
	priceHealthLastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "karpenter_hetzner",
		Name:      "price_health_last_success_timestamp_seconds",
		Help:      "Unix time of the last completed node price health scan.",
	})

	// imageCacheTotal counts image-resolution cache lookups by result (hit|miss).
	imageCacheTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "image_cache_total",
		Help:      "Total number of image-resolution cache lookups by result.",
	}, []string{"result"})

	// instanceTypeCacheTotal counts instance-type cache lookups by result
	// (hit|miss|stale).
	instanceTypeCacheTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "karpenter_hetzner",
		Name:      "instance_type_cache_total",
		Help:      "Total number of instance-type cache lookups by result.",
	}, []string{"result"})
)

func init() {
	crmetrics.Registry.MustRegister(
		serverCreateTotal,
		serverCreateErrorsTotal,
		serverCreateDurationSeconds,
		serverDeleteTotal,
		serverDeleteErrorsTotal,
		hcloudAPICallsTotal,
		driftDetectedTotal,
		instanceTypeCacheTotal,
		selectionSkippedTotal,
		imageResolutionErrorsTotal,
		rateLimitLimit,
		rateLimitRemaining,
		rateLimitReset,
		imageCacheTotal,
		orphanedServersReclaimedTotal,
		serverCreateWaitFailuresTotal,
		nodesPriceUnresolved,
		priceHealthLastSuccess,
	)
}

// SetNodesPriceUnresolved records how many nodes currently fail to price for reason.
func SetNodesPriceUnresolved(reason string, n int) {
	nodesPriceUnresolved.WithLabelValues(reason).Set(float64(n))
}

// SetPriceHealthLastSuccess records when a price health scan completed.
func SetPriceHealthLastSuccess(t time.Time) {
	priceHealthLastSuccess.Set(float64(t.Unix()))
}

// RecordServerCreateWaitFailure records a create whose action wait ended
// without the actions completing.
func RecordServerCreateWaitFailure(reason string) {
	serverCreateWaitFailuresTotal.WithLabelValues(reason).Inc()
}

// RecordOrphanReclaimed records one orphaned server deleted.
func RecordOrphanReclaimed() {
	orphanedServersReclaimedTotal.Inc()
}

// RecordRateLimit records the hcloud request budget and what is left of it.
func RecordRateLimit(limit, remaining float64) {
	rateLimitLimit.Set(limit)
	rateLimitRemaining.Set(remaining)
}

// RecordRateLimitReset records when the hcloud request budget resets (unix seconds).
func RecordRateLimitReset(unix float64) {
	rateLimitReset.Set(unix)
}

// RecordImageCache records an image-resolution cache lookup, result "hit" or "miss".
func RecordImageCache(result string) {
	imageCacheTotal.WithLabelValues(result).Inc()
}

// RecordServerCreate records a server create result and its duration.
// Call this once per Create() return, passing "success" or "error" and
// the wall-clock duration measured from the call's entry point.
func RecordServerCreate(result string, dur time.Duration) {
	serverCreateTotal.WithLabelValues(result).Inc()
	serverCreateDurationSeconds.Observe(dur.Seconds())
	hcloudAPICallsTotal.WithLabelValues("server_create", result).Inc()
}

// RecordServerCreateError records a failed server create by hcloud error code
// ("other" when the error carries none).
func RecordServerCreateError(code string) {
	serverCreateErrorsTotal.WithLabelValues(code).Inc()
}

// RecordServerDeleteError records a failed server delete by hcloud error code
// ("other" when the error carries none).
func RecordServerDeleteError(code string) {
	serverDeleteErrorsTotal.WithLabelValues(code).Inc()
}

// RecordServerDelete records a server delete result.
func RecordServerDelete(result string) {
	serverDeleteTotal.WithLabelValues(result).Inc()
	hcloudAPICallsTotal.WithLabelValues("server_delete", result).Inc()
}

// RecordDrift increments the drift counter for the given reason string
// (e.g. "ImageDrift", "NetworkDrift").
func RecordDrift(reason string) {
	driftDetectedTotal.WithLabelValues(reason).Inc()
}

// RecordSelectionSkipped records that instance-type selection passed over an
// architecture for a launch, e.g. reason "no_resolved_image". Call once per
// architecture per launch, not once per skipped instance type.
func RecordSelectionSkipped(arch, reason string) {
	selectionSkippedTotal.WithLabelValues(arch, reason).Inc()
}

// RecordImageResolutionError records a failed image lookup that did not prove the image
// absent, so the affected architecture kept its previously resolved ID.
func RecordImageResolutionError() {
	imageResolutionErrorsTotal.Inc()
}

// RecordCacheHit records an instance-type cache hit.
func RecordCacheHit() {
	instanceTypeCacheTotal.WithLabelValues("hit").Inc()
}

// RecordCacheMiss records an instance-type cache miss (triggers a fresh API fetch).
func RecordCacheMiss() {
	instanceTypeCacheTotal.WithLabelValues("miss").Inc()
}

// RecordCacheStale records that a refresh failed and the previously fetched
// catalogue was served instead. Nothing else surfaces this: serving stale keeps
// provisioning working, so the only symptom is a catalogue that quietly stops
// tracking hcloud. Alert on a sustained non-zero rate.
func RecordCacheStale() {
	instanceTypeCacheTotal.WithLabelValues("stale").Inc()
}
