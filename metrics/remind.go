package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var remindersCreated = makeCollector(prometheus.NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "reminders_created_count",
	Help: "Total number of reminders created",
}))

var remindersRefused = makeCollector(prometheus.NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "reminders_refused_count",
	Help: "Total number of reminders not set because the person had too many waiting already",
}))

var remindersTriggered = makeCollector(prometheus.NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "reminders_triggered_count",
	Help: "Total number of reminders triggered and delivered",
}))

var remindersGivenUp = makeCollector(prometheus.NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "reminders_given_up_count",
	Help: "Total number of reminders deleted because they could not be delivered",
}))

var remindersDeleted = makeCollector(prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "reminders_deleted_count",
	Help: "Total number of reminders deleted before they went off, by where they were deleted",
}, []string{"via"}))

var remindersActive = makeCollector(prometheus.NewGauge(prometheus.GaugeOpts{
	Name: metricPrefix + "reminders_active",
	Help: "Current number of active (pending) reminders",
}))

// RecordReminderCreated records a reminder being created
func RecordReminderCreated() {
	remindersCreated.Inc()
	remindersActive.Inc()
}

// RecordReminderRefused records a reminder not being set because the person had too many waiting already
func RecordReminderRefused() {
	remindersRefused.Inc()
}

// RecordReminderTriggered records a reminder being triggered and delivered
func RecordReminderTriggered() {
	remindersTriggered.Inc()
	remindersActive.Dec()
}

// RecordReminderGivenUp records a reminder being deleted because it could not be delivered
func RecordReminderGivenUp() {
	remindersGivenUp.Inc()
	remindersActive.Dec()
}

// RecordReminderDeleted records a reminder being deleted before it went off, via "dashboard" or "chat"
func RecordReminderDeleted(via string) {
	remindersDeleted.WithLabelValues(via).Inc()
	remindersActive.Dec()
}

// SetRemindersActive sets the current number of active reminders
func SetRemindersActive(count int) {
	remindersActive.Set(float64(count))
}
