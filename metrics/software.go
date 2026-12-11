package metrics

import "github.com/prometheus/client_golang/prometheus"

var softwareInfoRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "software_info_requests_count",
	Help: "Total number of software_info tool calls, by kind and outcome",
}, []string{"kind", "status"}))

// InitializeSoftwareInfoKind creates the series for a kind of the software_info tool, so it shows up at zero before
// its first call
func InitializeSoftwareInfoKind(kind string) {
	softwareInfoRequests.WithLabelValues(kind, "success")
	softwareInfoRequests.WithLabelValues(kind, "failure")
}

// RecordSoftwareInfo records a call of the software_info tool. An explained miss, such as a package that doesn't
// exist, is a success: the tool did its job.
func RecordSoftwareInfo(kind string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	softwareInfoRequests.WithLabelValues(kind, status).Inc()
}
