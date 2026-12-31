package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var personMemoryChanges = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "person_memory_changes_count",
	Help: "Total number of changes the bot made to what it has noticed about people, by action",
}, []string{"action"}))

var personMemoryRejectedChanges = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "person_memory_rejected_changes_count",
	Help: "Total number of changes to what it has noticed about people that the bot decided on but that broke the " +
		"rules, by reason",
}, []string{"reason"}))

var userMemories = makeCollector(prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: metricPrefix + "user_memories",
	Help: "How many memories the bot keeps about all people together, by where they come from (requested or noticed)",
}, []string{"source"}))

// RecordPersonMemoryChange records a change a pass made to what the bot has noticed about a person, by action:
// "add", "update" or "delete"
func RecordPersonMemoryChange(action string) {
	personMemoryChanges.WithLabelValues(action).Inc()
}

// RecordPersonMemoryRejectedChange records a change a pass decided on that broke the rules, by reason
func RecordPersonMemoryRejectedChange(reason string) {
	personMemoryRejectedChanges.WithLabelValues(reason).Inc()
}

// SetUserMemories sets how many memories the bot keeps about people, by where they come from: "requested" or
// "noticed"
func SetUserMemories(counts map[string]int) {
	for source, count := range counts {
		userMemories.WithLabelValues(source).Set(float64(count))
	}
}
