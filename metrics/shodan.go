package metrics

import "github.com/prometheus/client_golang/prometheus"

var shodanRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "shodan_requests_count",
	Help: "Total number of shodan tool calls, by kind and outcome",
}, []string{"kind", "status"}))

// InitializeShodanKind creates the series for a kind of the shodan tool, so they show up at zero before its first
// call
func InitializeShodanKind(kind string) {
	shodanRequests.WithLabelValues(kind, "success")
	shodanRequests.WithLabelValues(kind, "failure")
}

// RecordShodan records a call of the shodan tool. An explained miss, such as a host Shodan has no record of, is a
// success: the tool did its job.
func RecordShodan(kind string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	shodanRequests.WithLabelValues(kind, status).Inc()
}

var shodanQueryCredits = makeCollector(prometheus.NewGauge(prometheus.GaugeOpts{
	Name: metricPrefix + "shodan_query_credits",
	Help: "Query credits the Shodan account has left this month, as last read before a Trends search",
}))

// RecordShodanQueryCredits records how many query credits the Shodan account has left this month
func RecordShodanQueryCredits(credits int) {
	shodanQueryCredits.Set(float64(credits))
}
