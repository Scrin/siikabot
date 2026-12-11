package metrics

import "github.com/prometheus/client_golang/prometheus"

var calculations = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "calculations_count",
	Help: "Total number of programs the calculate tool ran, by outcome",
}, []string{"outcome"}))

var calculationDuration = makeCollector(prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    metricPrefix + "calculation_duration_seconds",
	Help:    "How long a program of the calculate tool took, its child process's start included",
	Buckets: defaultBuckets,
}, []string{"outcome"}))

// InitializeCalculation creates the series for an outcome of the calculate tool, so it shows up at zero before it
// first happens
func InitializeCalculation(outcome string) {
	calculations.WithLabelValues(outcome)
	calculationDuration.WithLabelValues(outcome)
}

// RecordCalculation records a program the calculate tool ran, and how it went: ok, error, step_limit, memory_limit
// or time_limit
func RecordCalculation(outcome string, durationSec float64) {
	calculations.WithLabelValues(outcome).Inc()
	calculationDuration.WithLabelValues(outcome).Observe(durationSec)
}
