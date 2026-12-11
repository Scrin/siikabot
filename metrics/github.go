package metrics

import "github.com/prometheus/client_golang/prometheus"

var gitHubActions = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "github_tool_requests_count",
	Help: "Total number of GitHub tool calls, by action and outcome",
}, []string{"action", "status"}))

// InitializeGitHubAction creates the series for an action of the GitHub tool, so it shows up at zero before its
// first call
func InitializeGitHubAction(action string) {
	gitHubActions.WithLabelValues(action, "success")
	gitHubActions.WithLabelValues(action, "failure")
}

// RecordGitHubAction records a call of the GitHub tool. An explained miss, such as a repository that doesn't
// exist, is a success: the tool did its job.
func RecordGitHubAction(action string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	gitHubActions.WithLabelValues(action, status).Inc()
}
