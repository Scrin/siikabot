package metrics

import "github.com/prometheus/client_golang/prometheus"

var hackerNewsRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "hacker_news_requests_count",
	Help: "Total number of hacker_news tool calls, by site, kind and outcome",
}, []string{"site", "kind", "status"}))

// InitializeHackerNews creates the series for a site and kind of the hacker_news tool, so they show up at zero
// before their first call
func InitializeHackerNews(site, kind string) {
	hackerNewsRequests.WithLabelValues(site, kind, "success")
	hackerNewsRequests.WithLabelValues(site, kind, "failure")
}

// RecordHackerNews records a call of the hacker_news tool. An explained miss, such as a story that doesn't exist,
// is a success: the tool did its job.
func RecordHackerNews(site, kind string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	hackerNewsRequests.WithLabelValues(site, kind, status).Inc()
}
