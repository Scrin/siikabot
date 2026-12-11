package metrics

import "github.com/prometheus/client_golang/prometheus"

var matrixServerInfoRequests = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "matrix_server_info_requests_count",
	Help: "Total number of matrix_server_info tool calls, by kind and outcome",
}, []string{"kind", "status"}))

// InitializeMatrixServerInfo creates the series for a kind of the matrix_server_info tool, so it shows up at zero
// before its first call
func InitializeMatrixServerInfo(kind string) {
	matrixServerInfoRequests.WithLabelValues(kind, "success")
	matrixServerInfoRequests.WithLabelValues(kind, "failure")
}

// RecordMatrixServerInfo records a call of the matrix_server_info tool. A server that couldn't be reached is a
// success: the tool did its job, and said so.
func RecordMatrixServerInfo(kind string, success bool) {
	status := "success"
	if !success {
		status = "failure"
	}
	matrixServerInfoRequests.WithLabelValues(kind, status).Inc()
}
