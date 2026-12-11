package metrics

import "github.com/prometheus/client_golang/prometheus"

var inspectSiteRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "inspect_site_requests_count",
	Help: "Total number of inspect_site tool calls, by kind and outcome",
}, []string{"kind", "status"}))

// InitializeInspectSite creates the series for a kind of the inspect_site tool, so it shows up at zero before its
// first call
func InitializeInspectSite(kind string) {
	inspectSiteRequests.WithLabelValues(kind, "success")
	inspectSiteRequests.WithLabelValues(kind, "failure")
}

// RecordInspectSite records a call of the inspect_site tool. A site that couldn't be reached is a success: the tool
// did its job, and said so.
func RecordInspectSite(kind string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	inspectSiteRequests.WithLabelValues(kind, status).Inc()
}
