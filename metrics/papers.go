package metrics

import "github.com/prometheus/client_golang/prometheus"

var papersRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "papers_requests_count",
	Help: "Total number of papers tool calls, by kind, source and outcome",
}, []string{"kind", "source", "status"}))

// InitializePapers creates the series for a kind and source of the papers tool, so they show up at zero before
// their first call
func InitializePapers(kind, source string) {
	papersRequests.WithLabelValues(kind, source, "success")
	papersRequests.WithLabelValues(kind, source, "failure")
}

// RecordPapers records a call of the papers tool. An explained miss, such as a paper that doesn't exist, is a
// success: the tool did its job.
func RecordPapers(kind, source string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	papersRequests.WithLabelValues(kind, source, status).Inc()
}
